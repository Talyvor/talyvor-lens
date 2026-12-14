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
)

// B30.25 — a £50.00 test purchase from the company's GBP account posts one money entry to Talyvor's revenue account
// and one lxc_ledger purchase row for the credits £50.00 buys at list, and the two reconcile. The same key again buys
// nothing twice; a purchase the account cannot cover, a live one before currency_accounts is cleared, the same key for
// another amount, credits too many to count, an agent's key, a role session and an account held for review (B30.149)
// move nothing.
func TestMoneyCreditRoutes_ATestPurchasePostsOneEntryAndOneMatchingCreditRow(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b3025-credits"
	confirmedAccounts(t, pool, ws) // B61.52
	reg := partners.NewRegistry(nil)
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetAccountPartners(reg)
	store.SetScreener(screening.NewScreener(pool, reg))
	gbp, err := store.OpenCurrencyAccount(ctx, ws, "", "GBP", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddTestMoney(ctx, ws, gbp.ID, 8000, "fund-b3025"); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Group(func(g chi.Router) {
		g.Use(reviewGate(store)) // as main.go mounts it
		mountMoneyAccountRoutes(g, store)
	})
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	as := func(who *auth.AuthContext, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/money/credits", strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	buy := func(body string) (int, map[string]any) { t.Helper(); return as(owner, body) }
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	fx, _ := reg.FX(ctx, economy.CapabilityCurrencyAccounts)
	q, err := fx.Quote(ctx, partners.FXQuoteRequest{ID: "expect", Sell: partners.Money{Minor: 5000, Currency: "GBP"}, Buy: "USD"})
	if err != nil {
		t.Fatal(err)
	}
	want := q.Buy.Minor * 100_000 // µLXC: $0.10 a credit

	code, out := buy(`{"amount_minor":5000,"currency":"GBP","idempotency_key":"b3025-1"}`)
	if code != http.StatusCreated || int64(out["credits_ulxc"].(float64)) != want {
		t.Fatalf("buy £50.00 = %d %v, want 201 and %d µLXC", code, out, want)
	}
	entry := out["entry_id"].(string)
	if code, again := buy(`{"amount_minor":5000,"currency":"GBP","idempotency_key":"b3025-1"}`); code != http.StatusCreated || again["entry_id"] != entry {
		t.Fatalf("the same purchase again = %d %v, want 201 answering entry %s", code, again, entry)
	}

	// One money entry: £50.00 from the company's account to Talyvor's revenue account, test money.
	if n := count(`SELECT count(*) FROM money_entries WHERE workspace_id = $1 AND kind = 'credit_purchase'`, ws); n != 1 {
		t.Fatalf("%d credit_purchase entries, want 1", n)
	}
	if n := count(`SELECT count(*) FROM money_postings p JOIN money_accounts a ON a.id = p.account_id WHERE p.entry_id = $1 AND p.funding = 'test'
		AND ((a.id = $2 AND p.amount_minor = -5000) OR (a.purpose = 'revenue' AND p.amount_minor = 5000))`, entry, gbp.ID); n != 2 {
		t.Fatalf("entry %s has %d of its two postings (company −£50.00, revenue +£50.00), want 2", entry, n)
	}
	// One lxc_ledger purchase row naming that entry, for the matching credits, test-funded.
	var amount int64
	var funding string
	if err := pool.QueryRow(ctx, `SELECT sum(amount)::bigint, min(metadata->>'funding') FROM lxc_ledger WHERE workspace_id = $1 AND type = 'purchase'
		AND metadata->>'money_entry_id' = $2`, ws, entry).Scan(&amount, &funding); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM lxc_ledger WHERE workspace_id = $1`, ws); n != 1 || amount != want || funding != "test" {
		t.Fatalf("lxc_ledger: %d rows, %d µLXC naming the entry, funding %q — want 1 row of %d, test", n, amount, funding, want)
	}
	// Test money backs nothing: no royalty is ever minted against it as if cash had paid.
	if n := count(`SELECT cash_backed_ulxc FROM lxc_balances WHERE workspace_id = $1`, ws); n != 0 {
		t.Fatalf("a test purchase left %d µLXC cash-backed, want 0", n)
	}
	if b, err := store.Balance(ctx, ws, gbp.ID); err != nil || b.AmountMinor != 3000 {
		t.Fatalf("the GBP account holds %+v (%v), want £30.00", b, err)
	}

	// £40.00 is more than the £30.00 left; live money waits for currency_accounts' clearance. Neither moves anything.
	if code, out := buy(`{"amount_minor":4000,"currency":"GBP","idempotency_key":"b3025-2"}`); code != http.StatusConflict {
		t.Errorf("buy £40.00 from £30.00 = %d %v, want 409", code, out)
	}
	code, out = buy(`{"amount_minor":1000,"currency":"GBP","funding":"live","idempotency_key":"b3025-3"}`)
	if msg, _ := out["error"].(string); code != http.StatusForbidden || !strings.Contains(msg, "class RED") {
		t.Errorf("a live purchase = %d %v, want 403 naming class RED", code, out)
	}
	// The first purchase's key for another amount is not a replay of it.
	if code, out := buy(`{"amount_minor":1000,"currency":"GBP","idempotency_key":"b3025-1"}`); code != http.StatusConflict {
		t.Errorf("the same key for £10.00 = %d %v, want 409", code, out)
	}
	// Pounds that would price at more credits than an int64 counts are refused once priced, never wrapped round.
	if code, out := buy(`{"amount_minor":92233720368547,"currency":"GBP","idempotency_key":"b3025-4"}`); code != http.StatusBadRequest {
		t.Errorf("buy credits too many to count = %d %v, want 400", code, out)
	}
	// Only the owner or an admin buys: an agent's key and a role session, even an admin's, are refused.
	for name, who := range map[string]*auth.AuthContext{
		"an agent's key": {WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-agent", Scopes: []string{"proxy"}},
		"a role session": {WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "finance", Role: "admin", Scopes: []string{auth.ScopeKeys}},
	} {
		if code, out := as(who, `{"amount_minor":1000,"currency":"GBP","idempotency_key":"b3025-5"}`); code != http.StatusForbidden {
			t.Errorf("%s buying = %d %v, want 403", name, code, out)
		}
	}
	if n := count(`SELECT count(*) FROM money_entries WHERE workspace_id = $1 AND kind = 'credit_purchase'`, ws) +
		count(`SELECT count(*) FROM lxc_ledger WHERE workspace_id = $1`, ws); n != 2 {
		t.Errorf("the refused purchases left %d entries and credit rows, want the first purchase's 2", n)
	}

	// An account held for review (B30.149) buys nothing, and is told so in the one neutral sentence.
	const held = "ws-b3025-credits-held"
	confirmedAccounts(t, pool, held)
	hgbp, err := store.OpenCurrencyAccount(ctx, held, "", "GBP", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddTestMoney(ctx, held, hgbp.ID, 8000, "fund-b3025-held"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO compliance_cases (id, workspace_id, kind, subject_kind, subject_id, name, outcome, status)
		VALUES ($1, $2, 'screening', 'account', $2, 'x', 'hit', 'held')`, "case-review-"+held, held); err != nil {
		t.Fatal(err)
	}
	heldOwner := &auth.AuthContext{WorkspaceID: held, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	if code, out := as(heldOwner, `{"amount_minor":1000,"currency":"GBP","idempotency_key":"b3025-6"}`); code != http.StatusForbidden ||
		out["code"] != accountReviewCode {
		t.Errorf("an account held for review buying = %d %v, want 403 %s", code, out, accountReviewCode)
	}
	if n := count(`SELECT count(*) FROM money_entries WHERE workspace_id = $1 AND kind = 'credit_purchase'`, held) +
		count(`SELECT count(*) FROM lxc_ledger WHERE workspace_id = $1`, held); n != 0 {
		t.Errorf("the held account's refused purchase left %d entries and credit rows, want 0", n)
	}
}
