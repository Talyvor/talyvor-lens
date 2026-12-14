package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/screening"
)

// b30155Merchants are the card merchants the nightly held (B30.155), and the listed names of the published lists (OFAC
// SDN and the UK list, 30 Nov 2026) each was close to: one word each, respelt, one of the two under six letters.
var b30155Merchants = map[string]string{"Tesco": "TEACO", "Shell": "SHELLEST", "Asda": "ASAD", "Steam": "STREAM", "Stripe": "STRIX"}

// b30155Lists is a Store holding those listed names, ARGOS, a one-word name listed exactly, and ARGOSY, which a merchant
// respells as closely as it respells ARGOS, at the live threshold.
func b30155Lists(t *testing.T, pool *pgxpool.Pool) *screening.Store {
	t.Helper()
	entries := []screening.Entry{
		{List: screening.ListOFAC, EntryID: "16005", Name: "TEACO", Kind: "entity"},
		{List: screening.ListOFAC, EntryID: "37479", Name: "SHELLEST", Kind: "vessel"},
		{List: screening.ListOFAC, EntryID: "15087", Name: "STREAM", Kind: "vessel"},
		{List: screening.ListUK, EntryID: "AQD0316", Name: "ASAD", Alias: true, Weak: true, Kind: "individual"},
		{List: screening.ListUK, EntryID: "CYB0029", Name: "STRIX", Kind: "individual"},
		{List: screening.ListOFAC, EntryID: "90001", Name: "ARGOS", Kind: "entity"},
		{List: screening.ListOFAC, EntryID: "90002", Name: "ARGOSY", Kind: "entity"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("list")) }))
	t.Cleanup(srv.Close)
	store := screening.NewStore(pool, []screening.Source{{List: screening.ListOFAC, URLs: []string{srv.URL},
		Parse: func([][]byte) ([]screening.Entry, string, error) { return entries, "", nil }}}, screening.DefaultFuzzyThreshold, 48*time.Hour)
	if err := store.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	return store
}

// B30.155 (Nick, 30 Nov: "narrow.") — merchants on a card batch close to a listed name only as a short one-word
// respelling are issued, each on one open compliance case an operator decides as a held one; a merchant listed exactly
// is still refused, and one close to a longer listed name as well held; the same names screened as a payee or a payment's payee are held, and as an account holder flagged
// for review, as before.
func TestB30155_ShortMerchantNamesOnACardBatchAreIssuedOnAnOpenCase(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b30155"
	lists := b30155Lists(t, pool)
	b := newB468Payer(t, pool, ws, "GBP", economy.OutsidePayee{Name: "Ada Lovelace", Country: "GB", SortCode: "200000", AccountNumber: "55779911"},
		func(store *economy.DualTokenStore, reg *partners.Registry) *money.Registry {
			reg.UseScreeningList(lists)
			return sandboxMoneyLayer(t, pool, store, reg)
		})

	var cards []economy.MoneyCard
	for _, m := range []string{"Tesco", "Shell", "Asda", "Steam", "Stripe"} {
		cards = append(cards, economy.MoneyCard{Merchant: m, CapMinor: 1000})
	}
	batch, err := b.store.RequestCardBatch(ctx, ws, economy.CardBatch{AgentID: b.acct.AgentID, Purpose: "Groceries and fuel", Currency: "GBP",
		IdempotencyKey: "shops", Cards: cards})
	if err != nil {
		t.Fatal(err)
	}
	if batch, err = b.store.ApproveCardBatch(ctx, ws, batch.ID, "owner"); err != nil || batch.Status != economy.CardBatchIssued {
		t.Fatalf("approve = %+v %v, want the five cards issued", batch, err)
	}
	if got, want := b4610Postings(t, pool, ws), "card_hold agent -5000; card_hold hold 5000"; got != want {
		t.Fatalf("approval posted %q, want %q", got, want)
	}
	b.balance(t, 45000)
	opened := map[string]string{} // merchant → case id
	for _, c := range batch.Cards {
		var id, status, outcome string
		var raw []byte
		if err := pool.QueryRow(ctx, `SELECT id, status, outcome, matches FROM compliance_cases WHERE workspace_id = $1 AND subject_id = $2`,
			ws, "card_issue:"+c.ID).Scan(&id, &status, &outcome, &raw); err != nil {
			t.Fatalf("%s: its case: %v", c.Merchant, err)
		}
		var ms []partners.ScreeningMatch
		_ = json.Unmarshal(raw, &ms)
		if status != screening.CaseOpen || outcome != partners.ScreenReview || len(ms) != 1 || ms[0].Listed != b30155Merchants[c.Merchant] ||
			ms[0].ScoreBPS <= 0 || ms[0].ScoreBPS >= 10_000 || !ms[0].ShortRespelling {
			t.Fatalf("%s: case %s %s %+v, want one open case naming %s and its score", c.Merchant, status, outcome, ms, b30155Merchants[c.Merchant])
		}
		opened[c.Merchant] = id
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM compliance_cases WHERE workspace_id = $1 AND subject_id LIKE 'card_issue:%'`, ws).Scan(&n); err != nil || n != 5 {
		t.Fatalf("%d card cases (%v), want one per card", n, err)
	}
	screener := screening.NewScreener(pool, b30155Registry(lists))
	if c, err := screener.Decide(ctx, opened["Tesco"], false, "operator", "it is the listed entity"); err != nil || c.Status != screening.CaseRefused {
		t.Fatalf("refuse the open case = %+v %v, want refused as a held one is", c, err)
	}

	argos, err := b.store.RequestCardBatch(ctx, ws, economy.CardBatch{AgentID: b.acct.AgentID, Purpose: "A kettle", Currency: "GBP",
		IdempotencyKey: "argos", Cards: []economy.MoneyCard{{Merchant: "Argos", CapMinor: 2000}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.store.ApproveCardBatch(ctx, ws, argos.ID, "owner"); !errors.Is(err, screening.ErrBlocked) {
		t.Fatalf("a card for a merchant listed exactly = %v, want refused as on a sanctions list", err)
	}
	both, err := b.store.RequestCardBatch(ctx, ws, economy.CardBatch{AgentID: b.acct.AgentID, Purpose: "A boat", Currency: "GBP",
		IdempotencyKey: "argossy", Cards: []economy.MoneyCard{{Merchant: "Argossy", CapMinor: 2000}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.store.ApproveCardBatch(ctx, ws, both.ID, "owner"); !errors.Is(err, screening.ErrHeld) {
		t.Fatalf("a merchant close to a short name and a longer one = %v, want held", err)
	}
	if got, want := b4610Postings(t, pool, ws), "card_hold agent -5000; card_hold hold 5000"; got != want {
		t.Fatalf("the refused and held cards posted: %q, want %q", got, want)
	}
	b.balance(t, 45000)

	for name := range b30155Merchants {
		if err := screener.ScreenPayee(ctx, ws, "payee-"+name, name, economy.CapabilityPaymentsOut); !errors.Is(err, screening.ErrHeld) {
			t.Errorf("payee %s = %v, want held", name, err)
		}
		if err := screener.ScreenPayment(ctx, screening.Payment{WorkspaceID: ws, ID: "pay-" + name, Capability: economy.CapabilityPaymentsOut,
			Direction: "out", Counterparty: name, AmountMinor: 100, Currency: "GBP", Funding: economy.FundingTest}); !errors.Is(err, screening.ErrHeld) {
			t.Errorf("a payment to %s = %v, want held", name, err)
		}
		if outcome, err := screener.ScreenAccountHolder(ctx, screening.AccountHolder{WorkspaceID: "ws-b30155-" + name, Name: name}); err != nil ||
			outcome != partners.ScreenReview {
			t.Errorf("account holder %s = %q %v, want a case for review", name, outcome, err)
		}
	}
}

func b30155Registry(lists *screening.Store) *partners.Registry {
	reg := partners.NewRegistry(nil)
	reg.UseScreeningList(lists)
	return reg
}
