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

// B41.110 — with payees outside GB and the EU set to "ask", the agent's $50.00 to a US payee is held for the owner's
// approval, saying so, and moves nothing; its £50.00 to a GB payee is not held, and the GB payment is on the ledger.
// Set to "block", the US payment is refused with no approval filed. Through the routes the app uses: PUT the rules,
// POST /v1/money/payments, GET the approval.
func TestB41110_PayeesOutsideGBAndTheEUAskedAbout_AUSPaymentIsHeldAndAGBOneIsNot(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b41110-places"
	if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix) VALUES ($1, $1, $1)`, ws); err != nil {
		t.Fatal(err)
	}
	registry := partners.NewRegistry(nil)
	screener := screening.NewScreener(pool, registry)
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetAccountPartners(registry)
	store.SetPayeeScreener(screener)
	store.SetScreener(screener)
	agent, err := store.CreateAgent(ctx, ws, "Buyer", "owner")
	if err != nil {
		t.Fatal(err)
	}
	accounts := map[string]string{}
	for _, cur := range []string{"GBP", "USD"} {
		if _, err := store.OpenCurrencyAccount(ctx, ws, "", cur, "test"); err != nil {
			t.Fatal(err)
		}
		acct, err := store.OpenCurrencyAccount(ctx, ws, agent.ID, cur, "test")
		if err != nil {
			t.Fatal(err)
		}
		accounts[cur] = acct.ID
		var partnerAccount string
		if err := pool.QueryRow(ctx, `SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'partner' AND currency = $2`, ws, cur).
			Scan(&partnerAccount); err != nil {
			t.Fatal(err)
		}
		if _, err := store.PostMoney(ctx, economy.MoneyEntry{WorkspaceID: ws, Capability: economy.CapabilityPaymentsIn, Kind: "test_top_up",
			IdempotencyKey: "top-up-" + cur, Funding: economy.FundingTest, Counterparty: "Test payer", Postings: []economy.MoneyPosting{
				{AccountID: partnerAccount, AmountMinor: -50_000}, {AccountID: acct.ID, AmountMinor: 50_000}}}); err != nil {
			t.Fatal(err)
		}
	}
	american, err := store.CreateOutsidePayee(ctx, ws, economy.OutsidePayee{Name: "Grace Hopper", Country: "US", RoutingNumber: "021000021", AccountNumber: "123456789"})
	if err != nil {
		t.Fatal(err)
	}
	british, err := store.CreateOutsidePayee(ctx, ws, economy.OutsidePayee{Name: "Ada Lovelace", Country: "GB", SortCode: "200000", AccountNumber: "55779911"})
	if err != nil {
		t.Fatal(err)
	}

	r := chi.NewRouter()
	mountMoneyPaymentRoutes(r, store)
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(auth.WithAuthContext(ctx, owner))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	rules := func(countries string) {
		t.Helper()
		code, out := call(http.MethodPut, "/v1/workspaces/"+ws+"/agents/"+agent.ID+"/rules", `{"payee_countries":`+countries+`}`)
		if code != http.StatusOK {
			t.Fatalf("PUT rules with payee_countries %s = %d %v, want 200", countries, code, out)
		}
		if got, _ := json.Marshal(out["payee_countries"]); !strings.Contains(string(got), `"*":`) {
			t.Fatalf("the rules saved read payee_countries %s, want %s", got, countries)
		}
	}
	pay := func(cur, payee, key string) (int, map[string]any) {
		return call(http.MethodPost, "/v1/money/payments", `{"payee_id":"`+payee+`","account_id":"`+accounts[cur]+
			`","currency":"`+cur+`","amount_minor":5000,"reference":"Invoice 41110","idempotency_key":"`+key+`"}`)
	}
	paymentsTo := func(payee string) (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM money_payments WHERE workspace_id = $1 AND payee_id = $2`, ws, payee).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	approvals := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_approvals WHERE agent_id = $1`, agent.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	rules(`{"GB":"allow","EU":"allow","*":"ask"}`)

	// $50.00 to the US payee: held for approval, and nothing paid out.
	code, out := pay("USD", american.ID, "k-us")
	if msg, _ := out["error"].(string); code != http.StatusForbidden || !strings.Contains(msg, "Approval apr_") || !strings.Contains(msg, "in US") {
		t.Fatalf("pay $50.00 to the US payee = %d %v, want 403 naming the approval and the payee's country", code, out)
	}
	if n := paymentsTo(american.ID); n != 0 {
		t.Fatalf("the held US payment made %d payments out, want none", n)
	}
	var approval string
	if err := pool.QueryRow(ctx, `SELECT id FROM agent_approvals WHERE agent_id = $1 AND status = 'pending'`, agent.ID).Scan(&approval); err != nil {
		t.Fatalf("the approval the US payment filed: %v", err)
	}
	if code, out := call(http.MethodGet, "/v1/workspaces/"+ws+"/agents/approvals/"+approval, ""); code != http.StatusOK ||
		out["payee_country_asked"] != true || out["payee_currency_asked"] != false {
		t.Fatalf("the approval reads %d %v, want it asked for the payee's country", code, out)
	}

	// £50.00 to the GB payee: not held, and its money left the agent's account.
	if code, out := pay("GBP", british.ID, "k-gb"); code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("pay £50.00 to the GB payee = %d %v, want paid", code, out)
	}
	if n := paymentsTo(british.ID); n != 1 {
		t.Fatalf("the GB payment made %d payments out, want one", n)
	}
	var posted int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(sum(amount_minor), 0) FROM money_postings WHERE account_id = $1`, accounts["GBP"]).
		Scan(&posted); err != nil || posted != 50_000-5_000 {
		t.Fatalf("the agent's GBP account's postings sum to %d (%v), want 45000 after the £50.00", posted, err)
	}

	// Blocked: the US payment is refused, and files no approval.
	rules(`{"GB":"allow","EU":"allow","*":"block"}`)
	before := approvals()
	if code, out := pay("USD", american.ID, "k-us-blocked"); code != http.StatusForbidden || !strings.Contains(out["error"].(string), "may not pay Grace Hopper") {
		t.Fatalf("pay $50.00 to the US payee once blocked = %d %v, want 403 refused", code, out)
	}
	if n := paymentsTo(american.ID); n != 0 || approvals() != before {
		t.Fatalf("the blocked US payment made %d payments out and %d approvals, want none", n, approvals()-before)
	}
}
