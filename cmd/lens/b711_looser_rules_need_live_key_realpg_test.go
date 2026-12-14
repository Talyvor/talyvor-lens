package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/screening"
	"github.com/talyvor/lens/internal/tenant"
)

// B71.1 — in a workspace that holds live money and has no passkey and no phone key, a session alone (opened with a code
// sent by text or email) no longer widens what an agent may spend of it: loosening its rules, boosting a limit,
// resuming it, approving its request, putting its end date back and connecting it to a service are refused with B58.7's
// sentence, the old rules stay in force and the agent still cannot pay more. A workspace that has only held test money
// loosens as before, one with a key is asked for its signature, and another workspace's session is refused.
func TestB711_LooserRulesWaitForALiveKey(t *testing.T) {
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
	// payer makes ws an agent whose rules allow £10.00 a payment and £100.00 a day, and another agent it pays; live puts £500.00 of live
	// money in the company's account and £100.00 of it in the agent's.
	payer := func(ws string, live bool) (agent, payee string) {
		t.Helper()
		if live {
			b587LiveMoney(t, pool, store, ws)
		} else if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix) VALUES ($1, $1, $1)`, ws); err != nil {
			t.Fatal(err)
		}
		confirmedAccounts(t, pool, ws)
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
		if live {
			var partner string
			if err := pool.QueryRow(ctx, `SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'partner'`, ws).Scan(&partner); err != nil {
				t.Fatal(err)
			}
			if _, err := store.PostMoney(ctx, economy.MoneyEntry{WorkspaceID: ws, Capability: economy.CapabilityPaymentsIn, Kind: "top_up",
				IdempotencyKey: "top-up-live", Funding: economy.FundingLive, Counterparty: "Payer", Postings: []economy.MoneyPosting{
					{AccountID: partner, AmountMinor: -500_00}, {AccountID: company.ID, AmountMinor: 500_00}}}); err != nil {
				t.Fatal(err)
			}
			// B71.3: live money reaches an agent only while the workspace has a key, so a keyless workspace's agent holds
			// some once its key was revoked after the move.
			if _, err := pool.Exec(ctx, `INSERT INTO workspace_device_keys (id, workspace_id, platform, public_key, attestation)
				VALUES ($1, $2, 'test', '\x00', '\x00')`, "dev_funding_"+ws, ws); err != nil {
				t.Fatal(err)
			}
			if _, err := store.MoveAgentMoney(ctx, ws, acct.ID, economy.ToAgent, 100_00, economy.FundingLive, "fund-live", "owner"); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE workspace_device_keys SET revoked_at = now() WHERE id = $1`, "dev_funding_"+ws); err != nil {
				t.Fatal(err)
			}
		}
		return a.ID, p.ID
	}
	sentence := economy.ErrKeyBeforeLivePayment.Error()
	looser := `{"currency":"GBP","max_per_payment_minor":5000,"daily_limit_minor":10000}`

	t.Run("no key and live money: the agent spends no more", func(t *testing.T) {
		const ws = "ws-b711-keyless-live"
		agent, payee := payer(ws, true)
		pay := func(key string) error {
			_, err := store.PayAgentMoney(ctx, ws, agent, economy.AgentMoneyPayment{ToAgentID: payee, AmountMinor: 20_00, Currency: "GBP",
				Funding: economy.FundingLive, IdempotencyKey: key})
			return err
		}
		if err := pay("before"); err == nil {
			t.Fatal("£20.00 under a £10.00 limit a payment was paid before any change")
		}
		if code, out := call(ws, http.MethodPut, "/v1/workspaces/"+ws+"/agents/"+agent+"/rules", looser); code != http.StatusForbidden || out["error"] != sentence {
			t.Errorf("loosening the rules on a session alone = %d %v, want 403 %q", code, out, sentence)
		}
		if rules, err := store.GetAgentRules(ctx, ws, agent); err != nil || rules.MaxPerPaymentMinor != 10_00 {
			t.Errorf("after the refusal the limit a payment is %d (%v), want £10.00 still in force", rules.MaxPerPaymentMinor, err)
		}
		_ = pay("after")
		var paid int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM money_entries e JOIN money_postings p ON p.entry_id = e.id
			WHERE e.workspace_id = $1 AND e.kind = 'agent_payment' AND p.funding = 'live'`, ws).Scan(&paid); err != nil {
			t.Fatal(err)
		}
		if paid != 0 {
			t.Errorf("the ledger holds %d live agent payment postings, want none: the agent paid more than its rules allowed", paid)
		}

		until := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		if code, out := call(ws, http.MethodPost, "/v1/workspaces/"+ws+"/agents/"+agent+"/rules/boosts",
			`{"rule":"max_per_payment_minor","value":9000,"until":"`+until+`"}`); code != http.StatusForbidden || out["error"] != sentence {
			t.Errorf("a boost on a session alone = %d %v, want 403 %q", code, out, sentence)
		}
		if err := store.PauseAgent(ctx, ws, agent, "test"); err != nil {
			t.Fatal(err)
		}
		if code, out := call(ws, http.MethodPost, "/v1/workspaces/"+ws+"/agents/"+agent+"/resume", ""); code != http.StatusForbidden || out["error"] != sentence {
			t.Errorf("resuming the agent on a session alone = %d %v, want 403 %q", code, out, sentence)
		}

		filed, err := store.RequestAgentDailyLimit(ctx, ws, agent, 200_00, "Stock for the weekend")
		if err != nil {
			t.Fatal(err)
		}
		if code, out := call(ws, http.MethodPost, "/v1/workspaces/"+ws+"/agents/"+agent+"/rules/proposals/"+filed.ID+"/approve", ""); code != http.StatusForbidden || out["error"] != sentence {
			t.Errorf("approving the agent's request for a higher daily limit on a session alone = %d %v, want 403 %q", code, out, sentence)
		}
		soon := time.Now().Add(24 * time.Hour).UTC()
		if _, err := store.UpdateAgent(ctx, ws, agent, economy.AgentChange{SetEndsAt: true, EndsAt: &soon}); err != nil {
			t.Fatalf("giving the agent an end date tightens, so it needs no key: %v", err)
		}
		later := soon.Add(30 * 24 * time.Hour).Format(time.RFC3339)
		if code, out := call(ws, http.MethodPatch, "/v1/workspaces/"+ws+"/agents/"+agent, `{"ends_at":"`+later+`"}`); code != http.StatusForbidden || out["error"] != sentence {
			t.Errorf("putting the agent's end date back on a session alone = %d %v, want 403 %q", code, out, sentence)
		}
		if _, err := store.GrantAgentService(ctx, ws, agent, "sandbox", economy.ServiceGrant{Abilities: []string{"search"}, LimitMinor: 900_00, Currency: "GBP"}, nil); !errors.Is(err, economy.ErrKeyBeforeLivePayment) {
			t.Errorf("letting the agent spend at a service on a session alone: %v, want %q", err, sentence)
		}

		if code, out := call(ws, http.MethodPut, "/v1/workspaces/"+ws+"/agents/"+agent+"/rules", `{"currency":"GBP","max_per_payment_minor":500,"daily_limit_minor":10000}`); code != http.StatusOK {
			t.Errorf("tightening the rules on a session alone = %d %v, want 200 at once", code, out)
		}
	})

	t.Run("only test money: the change saves", func(t *testing.T) {
		const ws = "ws-b711-sandbox"
		agent, _ := payer(ws, false)
		if code, out := call(ws, http.MethodPut, "/v1/workspaces/"+ws+"/agents/"+agent+"/rules", looser); code != http.StatusOK {
			t.Errorf("loosening the rules with only test money = %d %v, want 200", code, out)
		}
		if rules, err := store.GetAgentRules(ctx, ws, agent); err != nil || rules.MaxPerPaymentMinor != 50_00 {
			t.Errorf("the limit a payment is %d (%v), want £50.00 saved", rules.MaxPerPaymentMinor, err)
		}
	})

	t.Run("a live key: the change is asked for its signature", func(t *testing.T) {
		const ws = "ws-b711-keyed-live"
		agent, _ := payer(ws, true)
		if _, err := pool.Exec(ctx, `INSERT INTO workspace_device_keys (id, workspace_id, platform, public_key, attestation)
			VALUES ($1, $2, 'test', '\x00', '\x00')`, "dev_"+ws, ws); err != nil {
			t.Fatal(err)
		}
		if code, out := call(ws, http.MethodPut, "/v1/workspaces/"+ws+"/agents/"+agent+"/rules", looser); code != http.StatusForbidden ||
			!strings.EqualFold(fmt.Sprint(out["error"]), economy.ErrRulesUnsigned.Error()) {
			t.Errorf("an unsigned loosening with a key = %d %v, want 403 %q", code, out, economy.ErrRulesUnsigned.Error())
		}
	})

	t.Run("another workspace's session is refused", func(t *testing.T) {
		const ws = "ws-b711-victim"
		agent, _ := payer(ws, false)
		if code, out := call("ws-b711-other", http.MethodPut, "/v1/workspaces/"+ws+"/agents/"+agent+"/rules", looser); code != http.StatusForbidden {
			t.Errorf("another workspace loosening this one's agent = %d %v, want 403", code, out)
		}
		if rules, err := store.GetAgentRules(ctx, ws, agent); err != nil || rules.MaxPerPaymentMinor != 10_00 {
			t.Errorf("the limit a payment is %d (%v), want £10.00 unchanged", rules.MaxPerPaymentMinor, err)
		}
	})
}
