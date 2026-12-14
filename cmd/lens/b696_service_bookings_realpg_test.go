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

// b696Door is the Sandbox test service with its booking answer replaced: refused, or carrying package protection.
type b696Door struct {
	*partners.TestServiceProvider
	refuse, protected bool
}

func (d b696Door) Book(ctx context.Context, r partners.ServiceBookingRequest) (partners.ServiceBooking, error) {
	if d.refuse {
		return partners.ServiceBooking{}, errors.Join(partners.ErrServiceBookingRefused, errors.New("sold out"))
	}
	return d.TestServiceProvider.Book(ctx, r)
}

func (d b696Door) PackageProtection() bool { return d.protected }

// B69.6 on real Postgres — Juno, with €500.00 in its euro account, rules that ask the owner above €100.00, and the
// Sandbox test service connected with search and book (signed with the owner's phone), books chosen items of its own
// plans. Inside the rules a booking posts one hold, one payment naming the service and one receipt, and asking again
// books and pays nothing more. Above the rules, or above the service's own limit, it files one approval and moves
// nothing until the owner's signed yes. A service that does not book moves no money. Another agent and another
// workspace book nothing. The package guard refuses travel or a stay mixed with anything else, unless the service
// carries package protection.
func TestB696_BookOneItemInSandbox(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newB621World(t, "ws-b696")
	store, ws, juno := w.b.store, w.ws, w.payer
	store.SetServiceDoors(partners.NewServiceDoors("", ""))
	// B69.8: a booking's code is kept sealed, and a ticket is bought only in a named person's name.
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
	door := func(d b696Door) {
		doors := partners.NewServiceDoors("", "")
		d.TestServiceProvider = &partners.TestServiceProvider{}
		doors.Open("sandbox", d, true)
		store.SetServiceDoors(doors)
	}
	sign := func(challenge string) *passkey.Assertion {
		h := sha256.Sum256(devicekey.Message(challenge))
		sig, _ := ecdsa.SignASN1(rand.Reader, w.phone, h[:])
		return &passkey.Assertion{DeviceID: "dev_" + ws, Challenge: challenge, Signature: base64.RawURLEncoding.EncodeToString(sig)}
	}
	grant := func(limit int64) {
		t.Helper()
		g := economy.ServiceGrant{Abilities: []string{"search", "book"}, LimitMinor: limit, Currency: "EUR"}
		_, challenge, _, err := store.ServiceGrantChallenge(ctx, ws, juno, "sandbox", g)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.GrantAgentService(ctx, ws, juno, "sandbox", g, sign(challenge)); err != nil {
			t.Fatal(err)
		}
	}
	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := w.pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}
	entries := func(kind string) int {
		return count(`SELECT count(*) FROM money_entries WHERE workspace_id = $1 AND kind = $2`, ws, kind)
	}
	receipts := func() int {
		t.Helper()
		page, err := store.ThreadTimeline(ctx, ws, juno, "owner", "", 50)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, it := range page.Items {
			if it.Kind == economy.ThreadItemReceipt && it.Receipt.Payee.Name == "Sandbox test service" {
				n++
			}
		}
		return n
	}

	grant(50_000)
	for _, q := range []partners.ServiceQuery{
		{Kind: "events", FromDate: "2026-12-19", People: 1, Currency: "EUR"},
		{Kind: "stays", FromDate: "2026-12-18", ToDate: "2026-12-20", People: 1, Currency: "EUR"},
		{Kind: "flights", FromDate: "2026-12-18", People: 1, Currency: "EUR"},
		{Kind: "tables", FromDate: "2026-12-19", People: 1, Currency: "EUR"},
	} {
		if _, err := store.SearchService(ctx, ws, juno, "sandbox", q); err != nil {
			t.Fatal(err)
		}
	}
	const (
		quartet = "test_event-quartet_20261219"  // €45.00
		comedy  = "test_event-comedy_20261219"   // €22.00
		harbour = "test_stay-harbour_20261218"   // €284.00, two nights
		garden  = "test_stay-garden_20261218"    // €236.00, two nights
		flight  = "test_flight-evening_20261218" // €64.00
		bistro  = "test_table-bistro_20261219"   // free to hold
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

	// Inside the rules: one hold, one payment naming the service, one receipt; asked again, nothing more.
	concert, items := plan("Concert night", quartet)
	b, err := book(concert, items[quartet])
	if err != nil || b.Status != economy.BookingBooked {
		t.Fatalf("booking the quartet = %+v %v, want booked", b, err)
	}
	again, err := book(concert, items[quartet])
	if err != nil || again.ID != b.ID || again.Status != economy.BookingBooked {
		t.Fatalf("asking again = %+v %v, want the same booking", again, err)
	}
	if h, p := entries("service_booking_hold"), entries("service_booking"); h != 1 || p != 1 {
		t.Fatalf("the ledger holds %d holds and %d payments, want 1 and 1", h, p)
	}
	if n := count(`SELECT count(*) FROM money_entries WHERE workspace_id = $1 AND kind = 'service_booking' AND counterparty = 'Sandbox test service'
		AND memo = 'String quartet, stalls seat at Sandbox test service'`, ws); n != 1 {
		t.Fatal("the payment's entry does not name the service and what was booked")
	}
	if n := count(`SELECT count(*) FROM payment_proofs WHERE workspace_id = $1 AND payment_ref LIKE 'service_book:' || $2 || ':%'`, ws, b.ID); n != 1 {
		t.Fatalf("%d payment records, want 1", n)
	}
	if n := receipts(); n != 1 {
		t.Fatalf("Juno's thread shows %d receipts from the service, want 1", n)
	}
	w.b.balance(t, 500_00-45_00)

	// Above the rules: one approval, nothing moved, until the owner's signed yes.
	stay, items := plan("Weekend stay", harbour)
	_, err = book(stay, items[harbour])
	var need *economy.ApprovalNeededError
	if !errors.As(err, &need) || need.ApprovalID == "" {
		t.Fatalf("booking €284.00 = %v, want it waiting for the owner's approval", err)
	}
	if _, err := book(stay, items[harbour]); !errors.As(err, &need) {
		t.Fatalf("asking again before the approval = %v, want it still waiting", err)
	}
	if n := count(`SELECT count(*) FROM agent_approvals WHERE agent_id = $1 AND status = 'pending'`, juno); n != 1 {
		t.Fatalf("%d approvals wait, want 1", n)
	}
	if entries("service_booking_hold") != 1 || entries("service_booking") != 1 {
		t.Fatal("money moved before the owner approved")
	}
	w.b.balance(t, 500_00-45_00)
	w.approveSigned(t, need.ApprovalID)
	if b, err := book(stay, items[harbour]); err != nil || b.Status != economy.BookingBooked {
		t.Fatalf("booking once approved = %+v %v, want booked", b, err)
	}
	if entries("service_booking") != 2 {
		t.Fatal("the approved booking's payment did not post")
	}
	w.b.balance(t, 500_00-45_00-284_00)

	// The package guard: travel and a stay together, and either with an event or a table, are refused; events and
	// tables together are booked; a service carrying package protection lifts it.
	trip, tripItems := plan("Fly and stay", flight, garden)
	if b, err := book(trip, tripItems[flight]); err != nil || b.Status != economy.BookingBooked {
		t.Fatalf("the flight alone = %+v %v, want booked", b, err)
	}
	if _, err := book(trip, tripItems[garden]); !errors.Is(err, economy.ErrServicePackage) ||
		err.Error() != "A trip with travel and a stay waits for a protected partner." {
		t.Fatalf("a stay with the booked flight = %v, want the package line", err)
	}
	night, items := plan("Night out", bistro, quartet, flight, garden)
	if b, err := book(night, items[bistro]); err != nil || b.Status != economy.BookingBooked || b.Price != nil {
		t.Fatalf("the table = %+v %v, want booked with no money", b, err)
	}
	for _, ref := range []string{flight, garden} {
		if _, err := book(night, items[ref]); !errors.Is(err, economy.ErrServicePackage) {
			t.Fatalf("%s with a booked table = %v, want the package line", ref, err)
		}
	}
	if b, err := book(night, items[quartet]); err != nil || b.Status != economy.BookingBooked {
		t.Fatalf("an event with a table = %+v %v, want booked", b, err)
	}
	w.b.balance(t, 500_00-45_00-284_00-64_00-45_00)
	door(b696Door{protected: true})
	if _, err := book(trip, tripItems[garden]); errors.Is(err, economy.ErrServicePackage) || !errors.Is(err, economy.ErrAgentFunds) {
		t.Fatalf("a stay with the flight at a protected service = %v, want it past the guard, refused only for the €62.00 left", err)
	}

	// A service that does not book moves no money, and its booking shows no receipt.
	door(b696Door{refuse: true})
	refusedPlan, items := plan("Comedy", comedy)
	if _, err := book(refusedPlan, items[comedy]); !errors.Is(err, economy.ErrServiceBooking) {
		t.Fatalf("a refused booking = %v, want ErrServiceBooking", err)
	}
	if h, r, p := entries("service_booking_hold"), entries("service_booking_release"), entries("service_booking"); h != 5 || r != 1 || p != 4 {
		t.Fatalf("the ledger holds %d holds, %d given back and %d payments, want 5, 1 and 4", h, r, p)
	}
	w.b.balance(t, 500_00-45_00-284_00-64_00-45_00)
	if n := receipts(); n != 4 {
		t.Fatalf("Juno's thread shows %d receipts from the service, want 4", n)
	}

	// Above the service's own limit, inside the rules: one approval, nothing moved.
	door(b696Door{})
	if _, err := store.GrantAgentService(ctx, ws, juno, "sandbox", economy.ServiceGrant{Abilities: []string{"search", "book"}, LimitMinor: 20_00,
		Currency: "EUR"}, nil); err != nil {
		t.Fatalf("a narrower limit, unsigned: %v", err)
	}
	small, items := plan("Comedy again", comedy)
	if _, err := book(small, items[comedy]); !errors.As(err, &need) {
		t.Fatalf("€22.00 above the service's €20.00 = %v, want it waiting for the owner", err)
	}
	if n := count(`SELECT count(*) FROM agent_approvals WHERE id = $1 AND rule = 'service_limit'`, need.ApprovalID); n != 1 {
		t.Fatal("the approval does not say the service's limit asked")
	}
	w.b.balance(t, 500_00-45_00-284_00-64_00-45_00)

	// Another agent's key and another workspace book nothing.
	if _, err := store.BookPlanItem(ctx, ws, w.same, concert, items[comedy]); !errors.Is(err, economy.ErrPlanNotYours) {
		t.Fatalf("another agent booking Juno's plan = %v, want ErrPlanNotYours", err)
	}
	if _, err := store.BookPlanItem(ctx, w.other, w.far, concert, items[comedy]); !errors.Is(err, economy.ErrAgentNotFound) &&
		!errors.Is(err, economy.ErrPlanNotFound) {
		t.Fatalf("another workspace booking Juno's plan = %v, want not found", err)
	}
}
