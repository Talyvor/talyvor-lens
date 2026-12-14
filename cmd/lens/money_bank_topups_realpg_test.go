package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/screening"
)

// B30.26 — a test top-up of £50.00 by a payment from the owner's own bank answers where they authorise it and lands
// nothing; the partner's settled webhook then lands one money entry (the partner's account → Talyvor's revenue) and
// one lxc_ledger purchase row for the credits £50.00 buys at list, once however often it is told. A cancelled payment
// lands nothing, even when a settled notice follows it; so do a settled notice for another amount or with none (it is
// flagged for an operator), the same key for
// another amount, live money before pay_by_bank is cleared, and an agent's key.
func TestBankTopUp_CreditsLandOnlyOnTheSettledWebhook(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b3026-bank"
	confirmedAccounts(t, pool, ws) // B61.52
	reg := partners.NewRegistry(nil)
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetAccountPartners(reg)
	store.SetScreener(screening.NewScreener(pool, reg))
	gbp, err := store.OpenCurrencyAccount(ctx, ws, "", "GBP", "test")
	if err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Group(func(g chi.Router) {
		g.Use(reviewGate(store)) // as main.go mounts it
		mountMoneyAccountRoutes(g, store)
	})
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	call := func(who *auth.AuthContext, method, path, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	start := func(body string) (int, map[string]any) {
		t.Helper()
		return call(owner, http.MethodPost, "/v1/money/credits/bank", body)
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	landed := func() int {
		t.Helper()
		return count(`SELECT count(*) FROM money_entries WHERE workspace_id = $1 AND kind = 'bank_topup'`, ws) +
			count(`SELECT count(*) FROM lxc_ledger WHERE workspace_id = $1`, ws)
	}
	ledger := moneyLedger{store}
	settle := func(id, ref string, status money.Status, minor int64, detail string) error {
		t.Helper()
		_, _, err := ledger.SettleTransfer(ctx, money.SandboxName, money.Event{ID: id, Kind: money.EventTransfer, PartnerRef: ref,
			Status: status, Amount: money.Amount{Minor: minor, Asset: "GBP"}, Detail: detail})
		return err
	}

	fx, _ := reg.FX(ctx, economy.CapabilityCurrencyAccounts)
	q, err := fx.Quote(ctx, partners.FXQuoteRequest{ID: "expect", Sell: partners.Money{Minor: 5000, Currency: "GBP"}, Buy: "USD"})
	if err != nil {
		t.Fatal(err)
	}
	want := q.Buy.Minor * 100_000 // µLXC: $0.10 a credit

	// Asked for: priced, sent to the bank to authorise, and nothing credited yet.
	code, out := start(`{"amount_minor":5000,"currency":"GBP","idempotency_key":"b3026-1"}`)
	if code != http.StatusCreated || out["status"] != "pending" || int64(out["credits_ulxc"].(float64)) != want ||
		!strings.HasPrefix(out["authorise_url"].(string), "https://") || out["account_id"] != gbp.ID {
		t.Fatalf("top up £50.00 = %d %v, want 201 pending, an authorise_url, the GBP account and %d µLXC", code, out, want)
	}
	id, ref := out["id"].(string), out["partner_ref"].(string)
	if code, again := start(`{"amount_minor":5000,"currency":"GBP","idempotency_key":"b3026-1"}`); code != http.StatusCreated || again["id"] != id {
		t.Fatalf("the same top-up again = %d %v, want 201 answering %s", code, again, id)
	}
	if code, out := start(`{"amount_minor":1000,"currency":"GBP","idempotency_key":"b3026-1"}`); code != http.StatusConflict {
		t.Errorf("the same key for £10.00 = %d %v, want 409", code, out)
	}
	if n := landed(); n != 0 {
		t.Fatalf("before the partner settled it, %d entries and credit rows landed, want 0", n)
	}

	// Money in is confirmed: a settled notice with no amount, or no currency, lands nothing, leaves the top-up pending
	// and flags it for an operator.
	for i, amt := range []money.Amount{{}, {Minor: 5000}} {
		_, _, err := ledger.SettleTransfer(ctx, money.SandboxName, money.Event{ID: "evt-b3026-bare-" + string(rune('a'+i)),
			Kind: money.EventTransfer, PartnerRef: ref, Status: money.StatusCompleted, Amount: amt})
		if err == nil || landed() != 0 {
			t.Fatalf("a settled notice of %+v = %v with %d landed, want refused and nothing landed", amt, err, landed())
		}
	}
	var status string
	var flagged bool
	if err := pool.QueryRow(ctx, `SELECT status, flagged_at IS NOT NULL FROM money_bank_topups WHERE id = $1`, id).Scan(&status, &flagged); err != nil ||
		status != "pending" || !flagged {
		t.Fatalf("after settled notices with no amount or currency the top-up is %q, flagged %v (%v), want pending and flagged", status, flagged, err)
	}
	// A notice for another amount is not this payment: nothing lands, and it is still pending.
	if err := settle("evt-b3026-0", ref, money.StatusCompleted, 999999, ""); err == nil || landed() != 0 {
		t.Fatalf("a settled notice for £9,999.99 = %v with %d landed, want refused and nothing landed", err, landed())
	}
	// Settled: one entry and one credit row, however often the partner says so.
	for _, evt := range []string{"evt-b3026-1", "evt-b3026-2"} {
		if err := settle(evt, ref, money.StatusCompleted, 5000, ""); err != nil {
			t.Fatalf("settle %s: %v", evt, err)
		}
	}
	code, out = call(owner, http.MethodGet, "/v1/money/credits/bank/"+id, "")
	if code != http.StatusOK || out["status"] != "completed" || out["entry_id"] == "" {
		t.Fatalf("the top-up once settled = %d %v, want 200 completed with its entry", code, out)
	}
	entry := out["entry_id"].(string)
	if n := count(`SELECT count(*) FROM money_entries WHERE workspace_id = $1 AND kind = 'bank_topup'`, ws); n != 1 {
		t.Fatalf("%d bank_topup entries, want 1", n)
	}
	if n := count(`SELECT count(*) FROM money_postings p JOIN money_accounts a ON a.id = p.account_id WHERE p.entry_id = $1 AND p.funding = 'test'
		AND ((a.purpose = 'partner' AND p.amount_minor = -5000) OR (a.purpose = 'revenue' AND p.amount_minor = 5000))`, entry); n != 2 {
		t.Fatalf("entry %s has %d of its two postings (partner −£50.00, revenue +£50.00), want 2", entry, n)
	}
	var amount int64
	var funding string
	if err := pool.QueryRow(ctx, `SELECT sum(amount)::bigint, min(metadata->>'funding') FROM lxc_ledger WHERE workspace_id = $1 AND type = 'purchase'
		AND metadata->>'money_entry_id' = $2`, ws, entry).Scan(&amount, &funding); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM lxc_ledger WHERE workspace_id = $1`, ws); n != 1 || amount != want || funding != "test" {
		t.Fatalf("lxc_ledger: %d rows, %d µLXC naming the entry, funding %q — want 1 row of %d, test", n, amount, funding, want)
	}
	if b, err := store.Balance(ctx, ws, gbp.ID); err != nil || b.AmountMinor != 0 {
		t.Errorf("the GBP account holds %+v (%v), want £0.00: the money bought credits", b, err)
	}

	// Cancelled in the bank: nothing lands, and a settled notice after it does not bring it back.
	code, out = start(`{"amount_minor":2000,"currency":"GBP","idempotency_key":"b3026-2"}`)
	if code != http.StatusCreated {
		t.Fatalf("top up £20.00 = %d %v", code, out)
	}
	cancelled, cref := out["id"].(string), out["partner_ref"].(string)
	if err := settle("evt-b3026-3", cref, money.StatusFailed, 2000, "the payer cancelled it in their bank"); err != nil {
		t.Fatal(err)
	}
	if err := settle("evt-b3026-4", cref, money.StatusCompleted, 2000, ""); err != nil {
		t.Fatal(err)
	}
	if code, out := call(owner, http.MethodGet, "/v1/money/credits/bank/"+cancelled, ""); code != http.StatusOK || out["status"] != "failed" {
		t.Errorf("the cancelled top-up = %d %v, want failed", code, out)
	}
	if n := landed(); n != 2 {
		t.Errorf("after the cancelled top-up, %d entries and credit rows, want the first top-up's 2", n)
	}

	// A payment no top-up asked for is not found, so the partner sends it again.
	if err := settle("evt-b3026-5", "test_pbb_unknown", money.StatusCompleted, 5000, ""); !errors.Is(err, money.ErrNotFound) {
		t.Errorf("a notice for an unknown payment = %v, want money.ErrNotFound", err)
	}
	// Live money waits for pay_by_bank's clearance; an agent's key tops up nothing.
	code, out = start(`{"amount_minor":1000,"currency":"GBP","funding":"live","idempotency_key":"b3026-3"}`)
	if msg, _ := out["error"].(string); code != http.StatusForbidden || !strings.Contains(msg, "class AMBER") {
		t.Errorf("a live top-up = %d %v, want 403 naming class AMBER", code, out)
	}
	agent := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-agent", Scopes: []string{"proxy"}}
	if code, out := call(agent, http.MethodPost, "/v1/money/credits/bank", `{"amount_minor":1000,"currency":"GBP","idempotency_key":"b3026-4"}`); code != http.StatusForbidden {
		t.Errorf("an agent's key topping up = %d %v, want 403", code, out)
	}
	if n := count(`SELECT count(*) FROM money_bank_topups WHERE workspace_id = $1`, ws); n != 2 {
		t.Errorf("%d top-ups kept, want the two the owner started", n)
	}
}
