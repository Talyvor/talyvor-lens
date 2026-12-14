package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/screening"
	"github.com/talyvor/lens/internal/tenant"
)

// B71.3 — closing B71.1's boundary: a workspace with no passkey and no phone key that has never held live money loosens
// an agent's rules on a session alone (B71.1 lets it, as nothing live is at stake yet). Live money that then arrives no
// longer reaches the agent: paid in quoting the agent's reference it lands in the company account, and the owner's move
// of it to the agent is refused with B58.7's sentence, so the agent pays none of it inside the looser rules. With a live
// key the same money reaches the agent as before, and another workspace's session is refused.
func TestB713_LiveMoneyReachesAnAgentOnlyOnceTheWorkspaceHasAKey(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := economy.WithUseCountry(context.Background(), "GB")
	registry := partners.NewRegistry(nil)
	screener := screening.NewScreener(pool, registry)
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetAccountPartners(registry)
	store.SetPayeeScreener(screener)
	store.SetScreener(screener)
	r := chi.NewRouter()
	r.Group(func(g chi.Router) { // as main.go mounts them, so another workspace's session meets the real guard
		g.Use(workspaceIsolationMiddleware)
		mountAgentAccountRoutes(g, store, tenant.NewStore(pool))
		mountMoneyAccountRoutes(g, store)
	})
	call := func(ws, method, path, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner-" + ws, Scopes: []string{auth.ScopeKeys}}
		req = req.WithContext(auth.WithAuthContext(economy.WithUseCountry(req.Context(), "GB"), owner))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	// payer makes ws, cleared for live money and holding none, with an agent allowed £10.00 a payment, another agent it
	// may pay, and a phone key when keyed. It answers the agent, its GBP account and the company's.
	type setup struct{ agent, payee, account, company, companyRef string }
	payer := func(ws string, keyed bool) setup {
		t.Helper()
		b587LiveMoney(t, pool, store, ws)
		confirmedAccounts(t, pool, ws)
		if keyed {
			if _, err := pool.Exec(ctx, `INSERT INTO workspace_device_keys (id, workspace_id, platform, public_key, attestation)
				VALUES ($1, $2, 'test', '\x00', '\x00')`, "dev_"+ws, ws); err != nil {
				t.Fatal(err)
			}
		}
		company, err := store.OpenCurrencyAccount(ctx, ws, "", "GBP", "test")
		if err != nil {
			t.Fatal(err)
		}
		a, err := store.CreateAgent(ctx, ws, "Buyer", "owner")
		if err != nil {
			t.Fatal(err)
		}
		p, err := store.CreateAgent(ctx, ws, "Seller", "owner")
		if err != nil {
			t.Fatal(err)
		}
		acct, err := store.OpenCurrencyAccount(ctx, ws, a.ID, "GBP", "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.OpenCurrencyAccount(ctx, ws, p.ID, "GBP", "test"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SetAgentRules(ctx, ws, a.ID, economy.AgentRules{Currency: "GBP", MaxPerPaymentMinor: 10_00, DailyLimitMinor: 100_00}); err != nil {
			t.Fatal(err)
		}
		return setup{agent: a.ID, payee: p.ID, account: acct.ID, company: company.ID, companyRef: company.PartnerAccountRef}
	}
	// arrive pays £100.00 of live money in at the company's details, quoting the agent's payment reference when quote is set.
	arrive := func(ws string, s setup, key string, quote bool) {
		t.Helper()
		var ref string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(payment_reference, '') FROM money_accounts WHERE id = $1`, s.account).Scan(&ref); err != nil || ref == "" {
			t.Fatalf("the agent's account has no payment reference (%q, %v)", ref, err)
		}
		if !quote {
			ref = ""
		}
		if _, err := store.ReceivePayment(ctx, economy.InboundPayment{PartnerAccountRef: s.companyRef, PartnerRef: key, Payer: "Customer Ltd",
			Reference: "Invoice " + ref, AmountMinor: 100_00, Currency: "GBP", Funding: economy.FundingLive}); err != nil {
			t.Fatal(err)
		}
	}
	live := func(account string) int64 {
		t.Helper()
		var n int64
		if err := pool.QueryRow(ctx, `SELECT COALESCE(sum(amount_minor), 0)::bigint FROM money_postings WHERE account_id = $1 AND funding = 'live'`,
			account).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	agentPaid := func(ws string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM money_entries e JOIN money_postings p ON p.entry_id = e.id
			WHERE e.workspace_id = $1 AND e.kind = 'agent_payment' AND p.funding = 'live' AND p.amount_minor > 0`, ws).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	pay := func(ws string, s setup, key string) error {
		_, err := store.PayAgentMoney(ctx, ws, s.agent, economy.AgentMoneyPayment{ToAgentID: s.payee, AmountMinor: 20_00, Currency: "GBP",
			Funding: economy.FundingLive, IdempotencyKey: key})
		return err
	}
	sentence := economy.ErrKeyBeforeLivePayment.Error()
	looser := `{"currency":"GBP","max_per_payment_minor":5000,"daily_limit_minor":10000}`
	fund := func(key string) string {
		return `{"direction":"to_agent","amount_minor":5000,"idempotency_key":"` + key + `","funding":"live"}`
	}

	t.Run("no key: loosened first, the live money that arrives after never reaches the agent", func(t *testing.T) {
		const ws = "ws-b713-keyless"
		s := payer(ws, false)
		if code, out := call(ws, http.MethodPut, "/v1/workspaces/"+ws+"/agents/"+s.agent+"/rules", looser); code != http.StatusOK {
			t.Fatalf("loosening with no live money yet = %d %v, want 200 (B71.1 lets it)", code, out)
		}
		arrive(ws, s, "in-"+ws, true)
		if got := live(s.account); got != 0 {
			t.Errorf("the agent's account holds %d of live money paid in quoting its reference, want none until a key", got)
		}
		if got := live(s.company); got != 100_00 {
			t.Errorf("the company account holds %d of the live money paid in, want 10000 held there", got)
		}
		if code, out := call(ws, http.MethodPost, "/v1/money/accounts/"+s.account+"/funding", fund("move-1")); code != http.StatusForbidden || out["error"] != sentence {
			t.Errorf("moving live money to the agent on a session alone = %d %v, want 403 %q", code, out, sentence)
		}
		if got := live(s.account); got != 0 {
			t.Errorf("after the refusal the agent's account holds %d of live money, want none kept", got)
		}
		_ = pay(ws, s, "pay-1")
		if n := agentPaid(ws); n != 0 {
			t.Errorf("the ledger holds %d live agent payments, want none: the agent paid live money inside rules nobody signed", n)
		}
	})

	t.Run("a live key: the money reaches the agent and it pays as today", func(t *testing.T) {
		const ws = "ws-b713-keyed"
		s := payer(ws, true)
		arrive(ws, s, "in-"+ws, true)
		if got := live(s.account); got != 100_00 {
			t.Errorf("with a key the agent's account holds %d of the live money paid in quoting its reference, want 10000", got)
		}
		arrive(ws, s, "in-company-"+ws, false)
		if code, out := call(ws, http.MethodPost, "/v1/money/accounts/"+s.account+"/funding", fund("move-1")); code != http.StatusCreated {
			t.Errorf("with a key, moving live money to the agent = %d %v, want 201", code, out)
		}
		if err := pay(ws, s, "pay-small"); err == nil {
			t.Error("£20.00 under the £10.00 limit a payment was paid")
		}
		if _, err := store.PayAgentMoney(ctx, ws, s.agent, economy.AgentMoneyPayment{ToAgentID: s.payee, AmountMinor: 5_00, Currency: "GBP",
			Funding: economy.FundingLive, IdempotencyKey: "pay-5"}); err != nil {
			t.Errorf("with a key the agent pays £5.00 inside its rules: %v", err)
		}
		if n := agentPaid(ws); n != 1 {
			t.Errorf("the ledger holds %d live agent payments, want the one", n)
		}
	})

	t.Run("another workspace's session is refused", func(t *testing.T) {
		const ws = "ws-b713-victim"
		s := payer(ws, false)
		if code, out := call("ws-b713-other", http.MethodPut, "/v1/workspaces/"+ws+"/agents/"+s.agent+"/rules", looser); code != http.StatusForbidden {
			t.Errorf("another workspace loosening this one's agent = %d %v, want 403", code, out)
		}
		if code, _ := call("ws-b713-other", http.MethodPost, "/v1/money/accounts/"+s.account+"/funding", fund("move-x")); code < 400 {
			t.Errorf("another workspace moving money to this one's agent = %d, want refused", code)
		}
		if got := live(s.account); got != 0 {
			t.Errorf("the agent's account holds %d of live money, want none", got)
		}
	})
}
