package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"testing"

	"github.com/talyvor/lens/internal/devicekey"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
)

// B69.9 on real Postgres — Juno, with €500.00 in its euro account and rules that ask the owner above €20.00, asks once
// for a whole plan. Lens names the plan, every chosen item with its price and the total, the owner signs that with the
// phone's key, and Juno books each item without asking again: one approval, one payment per priced item, and a retry
// pays nothing more. An item added after the yes, a price above the signed one, an expired approval or a plan approval
// whose kept digest or items no longer match what was signed books nothing under it. Another agent and another
// workspace are refused, and the package guard judges the whole plan.
func TestB699_OneSignedYesForAWholePlan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newB621World(t, "ws-b699")
	store, ws, juno := w.b.store, w.ws, w.payer
	store.SetServiceDoors(partners.NewServiceDoors("", ""))
	if _, err := store.SetAgentRules(ctx, ws, juno, economy.AgentRules{Currency: "EUR", MaxPerPaymentMinor: 300_00, ApprovalAboveMinor: 20_00}); err != nil {
		t.Fatal(err)
	}
	kek := make([]byte, envelope.KEKLen)
	_, _ = rand.Read(kek)
	ring, err := envelope.NewKeyring(kek)
	if err != nil {
		t.Fatal(err)
	}
	store.SetTravellerKeyring(ring)
	goer, err := store.AddTraveller(ctx, ws, economy.TravellerInput{GivenNames: "Juno", Surname: "Marchetti"})
	if err != nil {
		t.Fatal(err)
	}
	g := economy.ServiceGrant{Abilities: []string{"search", "book"}, LimitMinor: 500_00, Currency: "EUR"}
	_, challenge, _, err := store.ServiceGrantChallenge(ctx, ws, juno, "sandbox", g)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(devicekey.Message(challenge))
	sig, _ := ecdsa.SignASN1(rand.Reader, w.phone, h[:])
	if _, err := store.GrantAgentService(ctx, ws, juno, "sandbox", g, &passkey.Assertion{DeviceID: "dev_" + ws, Challenge: challenge,
		Signature: base64.RawURLEncoding.EncodeToString(sig)}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []partners.ServiceQuery{
		{Kind: "events", FromDate: "2026-12-19", People: 1, Currency: "EUR"},
		{Kind: "tables", FromDate: "2026-12-19", People: 1, Currency: "EUR"},
		{Kind: "stays", FromDate: "2026-12-18", ToDate: "2026-12-20", People: 1, Currency: "EUR"},
		{Kind: "flights", FromDate: "2026-12-18", People: 1, Currency: "EUR"},
	} {
		if _, err := store.SearchService(ctx, ws, juno, "sandbox", q); err != nil {
			t.Fatal(err)
		}
	}
	const (
		quartet = "test_event-quartet_20261219"  // €45.00
		comedy  = "test_event-comedy_20261219"   // €22.00
		bistro  = "test_table-bistro_20261219"   // free to hold
		garden  = "test_stay-garden_20261218"    // €236.00
		flight  = "test_flight-evening_20261218" // €64.00
	)
	plan := func(title string, refs ...string) (string, map[string]string) {
		t.Helper()
		p, err := store.CreatePlan(ctx, ws, juno, title, 1)
		if err != nil {
			t.Fatal(err)
		}
		items := map[string]string{}
		for _, ref := range refs {
			_, it, err := store.AddPlanOption(ctx, ws, juno, p.ID, "sandbox", ref, economy.PlanItemChosen)
			if err != nil {
				t.Fatal(err)
			}
			items[ref] = it.ID
		}
		return p.ID, items
	}
	book := func(planID, itemID string) (economy.ServiceBooking, error) {
		return store.BookPlanItemFor(ctx, ws, juno, planID, itemID, []string{goer.ID})
	}
	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := w.pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}
	payments := func() int {
		return count(`SELECT count(*) FROM money_entries WHERE workspace_id = $1 AND kind = 'service_booking'`, ws)
	}
	approvals := func() int { return count(`SELECT count(*) FROM agent_approvals WHERE agent_id = $1`, juno) }
	ask := func(planID string) economy.PlanApproval {
		t.Helper()
		a, err := store.RequestPlanApproval(ctx, ws, juno, planID)
		if err != nil || a.Status != "pending" || a.ApprovalID == "" || len(a.Plan.Digest) != 64 {
			t.Fatalf("asking for the plan = %+v %v, want one pending approval with a digest", a, err)
		}
		return a
	}
	asks := func(what string, err error) {
		t.Helper()
		var need *economy.ApprovalNeededError
		if !errors.As(err, &need) || need.ApprovalID == "" {
			t.Fatalf("%s = %v, want it to ask the owner again", what, err)
		}
	}

	// One signed yes names the plan, each item with its price, and the total; then each item books without asking again.
	night, items := plan("Night out", quartet, bistro)
	a := ask(night)
	if again := ask(night); again.ApprovalID != a.ApprovalID {
		t.Fatal("asking again for the same plan filed a second approval")
	}
	if a.Plan.PlanID != night || a.Plan.TotalMinor != 45_00 || a.Plan.Currency != "EUR" || len(a.Plan.Items) != 2 {
		t.Fatalf("the plan approval names %+v, want the plan, its two items and €45.00", a.Plan)
	}
	shown, err := store.GetAgentApproval(ctx, ws, a.ApprovalID)
	if err != nil || shown.Plan == nil || shown.Plan.Digest != a.Plan.Digest || shown.Memo != "EUR 45.00 to book Night out · 2 bookings" {
		t.Fatalf("the owner's approval = %+v %v, want the plan named with its total", shown, err)
	}
	if b, err := book(night, items[quartet]); !errors.As(err, new(*economy.ApprovalNeededError)) || b.Status == economy.BookingBooked {
		t.Fatalf("booking before the yes = %+v %v, want it asked about", b, err)
	}
	if payments() != 0 {
		t.Fatal("money moved before the owner's yes")
	}
	w.approveSigned(t, a.ApprovalID)
	if n := count(`SELECT count(*) FROM agent_approvals WHERE id = $1 AND owner_key_kind = 'device' AND owner_statement LIKE '%' || $2 || '%'
		AND owner_statement LIKE '%"total_minor":4500%'`, a.ApprovalID, a.Plan.Digest); n != 1 {
		t.Fatal("the owner's signature is not over the plan's digest and total")
	}
	before := approvals()
	for _, ref := range []string{quartet, quartet} {
		if b, err := book(night, items[ref]); err != nil || b.Status != economy.BookingBooked {
			t.Fatalf("booking %s under the plan approval = %+v %v, want booked", ref, b, err)
		}
	}
	if payments() != 1 || approvals() != before {
		t.Fatalf("%d payments and %d new approvals, want 1 payment and no new approval", payments(), approvals()-before)
	}
	w.b.balance(t, 500_00-45_00)
	b, _ := book(night, items[quartet])
	proof, err := store.PaymentProof(ctx, ws, "service_book:"+b.ID+":1")
	if err != nil || proof.Rule != economy.ProofRulePlan || proof.ApprovalID != a.ApprovalID || !proof.Verified || proof.Shown.Plan == nil ||
		proof.Shown.Plan.Digest != a.Plan.Digest || proof.Sent.AmountMinor != 45_00 {
		t.Fatalf("the payment's record = %+v %v, want the signed plan approval, verified, and the €45.00 sent", proof, err)
	}

	// An item added after the yes is not covered: it asks again, and a new yes for the plan books it.
	if _, _, err := store.AddPlanOption(ctx, ws, juno, night, "sandbox", comedy, economy.PlanItemChosen); err != nil {
		t.Fatal(err)
	}
	p, _ := store.GetPlan(ctx, ws, night)
	for _, it := range p.Items {
		if it.Ref == comedy {
			items[comedy] = it.ID
		}
	}
	_, err = book(night, items[comedy])
	asks("an item added after the yes", err)
	if payments() != 1 {
		t.Fatal("an item added after the yes was paid")
	}
	second := ask(night)
	if second.ApprovalID == a.ApprovalID || second.Plan.TotalMinor != 22_00 || len(second.Plan.Items) != 2 {
		t.Fatalf("the new plan approval = %+v, want the comedy and the table, €22.00", second)
	}
	w.approveSigned(t, second.ApprovalID)
	for _, ref := range []string{comedy, bistro} {
		if b, err := book(night, items[ref]); err != nil || b.Status != economy.BookingBooked {
			t.Fatalf("booking %s under the new yes = %+v %v, want booked", ref, b, err)
		}
	}
	w.b.balance(t, 500_00-45_00-22_00)
	for _, ap := range []economy.PlanApproval{a, second} {
		if n := count(`SELECT count(*) FROM service_bookings WHERE plan_approval_id = $1 HAVING sum(amount_minor) <= $2`,
			ap.ApprovalID, ap.Plan.TotalMinor); n != 1 {
			t.Fatalf("the bookings under %s passed its total", ap.ApprovalID)
		}
	}

	// A price above the signed amount asks again and moves nothing; the unchanged item still books.
	dearer, items := plan("Second night", quartet, comedy)
	w.approveSigned(t, ask(dearer).ApprovalID)
	if _, err := w.pool.Exec(ctx, `UPDATE plan_items SET price_minor = 30_00 WHERE id = $1`, items[comedy]); err != nil {
		t.Fatal(err)
	}
	_, err = book(dearer, items[comedy])
	asks("the comedy at €30.00 after a yes for €22.00", err)
	if b, err := book(dearer, items[quartet]); err != nil || b.Status != economy.BookingBooked {
		t.Fatalf("the unchanged quartet = %+v %v, want booked", b, err)
	}
	w.b.balance(t, 500_00-45_00-22_00-45_00)

	// An expired plan approval books nothing more.
	late, items := plan("Third night", quartet, comedy)
	expired := ask(late)
	w.approveSigned(t, expired.ApprovalID)
	if _, err := w.pool.Exec(ctx, `UPDATE agent_approvals SET expires_at = now() - interval '1 second' WHERE id = $1`, expired.ApprovalID); err != nil {
		t.Fatal(err)
	}
	_, err = book(late, items[quartet])
	asks("booking under an expired plan approval", err)

	// What Lens keeps of a plan approval must be what was signed: a changed digest, dearer items, or a statement that
	// no longer adds up each book nothing. Each change is undone before the next, so each is refused on its own.
	kept, items := plan("Fourth night", quartet, comedy)
	tampered := ask(kept)
	w.approveSigned(t, tampered.ApprovalID)
	for _, change := range []struct{ do, undo string }{
		{`UPDATE plan_approvals SET digest = repeat('0', 64) WHERE plan_id = $1 AND $2 <> ''`,
			`UPDATE plan_approvals SET digest = $2 WHERE plan_id = $1`},
		{`UPDATE plan_approvals SET total_minor = 7500, items = jsonb_set(items, '{1,amount_minor}', '3000') WHERE plan_id = $1 AND $2 <> ''`,
			`UPDATE plan_approvals SET total_minor = 6700, items = jsonb_set(items, '{1,amount_minor}', to_jsonb(6700 - (items->0->>'amount_minor')::bigint))
				WHERE plan_id = $1 AND $2 <> ''`},
		{`UPDATE agent_approvals SET owner_statement = replace(owner_statement, '"total_minor":6700', '"total_minor":7500')
			WHERE id = (SELECT id FROM agent_approvals WHERE workspace_id = 'ws-b699' AND memo LIKE '%Fourth night%') AND $1 <> $2`,
			`UPDATE agent_approvals SET owner_statement = replace(owner_statement, '"total_minor":7500', '"total_minor":6700')
				WHERE id = (SELECT id FROM agent_approvals WHERE workspace_id = 'ws-b699' AND memo LIKE '%Fourth night%') AND $1 <> $2`},
	} {
		for _, sql := range []string{change.do, change.undo} {
			if tag, err := w.pool.Exec(ctx, sql, kept, tampered.Plan.Digest); err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("%q: %v", sql, err)
			}
			if sql == change.do {
				if _, err := book(kept, items[quartet]); !errors.Is(err, economy.ErrPlanApprovalTampered) {
					t.Fatalf("booking after %q = %v, want it refused", change.do, err)
				}
			}
		}
	}
	w.b.balance(t, 500_00-45_00-22_00-45_00)
	if b, err := book(kept, items[quartet]); err != nil || b.Status != economy.BookingBooked {
		t.Fatalf("booking once every change is undone = %+v %v, want booked", b, err)
	}
	w.b.balance(t, 500_00-45_00-22_00-45_00-45_00)

	// Another agent's key and another workspace ask for nothing; the package guard judges the whole plan.
	if _, err := store.RequestPlanApproval(ctx, ws, w.same, night); !errors.Is(err, economy.ErrPlanNotYours) {
		t.Fatalf("another agent asking for Juno's plan = %v, want ErrPlanNotYours", err)
	}
	if _, err := store.RequestPlanApproval(ctx, w.other, w.far, night); !errors.Is(err, economy.ErrPlanNotFound) &&
		!errors.Is(err, economy.ErrAgentNotFound) {
		t.Fatalf("another workspace asking for Juno's plan = %v, want not found", err)
	}
	trip, _ := plan("Fly and stay", flight, garden)
	if _, err := store.RequestPlanApproval(ctx, ws, juno, trip); !errors.Is(err, economy.ErrServicePackage) {
		t.Fatalf("a plan with a flight and a stay = %v, want the package line", err)
	}
}
