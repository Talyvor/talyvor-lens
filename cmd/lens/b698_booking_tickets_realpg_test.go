package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/devicekey"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
)

// B69.8 on real Postgres — Juno books a concert for two and a table in its plan "Concert night". A ticket is bought
// only in named people's names and never beyond the seller's limit (two), both checked before any money is held. Once
// booked, the booking code and the two tickets are kept sealed: neither is in the clear in the database, in what Juno's
// tools answer, in the thread or on the plan's public page; only the owner, signed in, reads the code and downloads a
// ticket, and every key is 403. The item turns booked, and the plan turns booked once every chosen item is. The thread
// shows each booking naming the service.
func TestB698_TicketsAndBookingCodesKeptInThePlan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newB621World(t, "ws-b698")
	store, ws, juno := w.b.store, w.ws, w.payer
	kek := make([]byte, envelope.KEKLen)
	_, _ = rand.Read(kek)
	ring, err := envelope.NewKeyring(kek)
	if err != nil {
		t.Fatal(err)
	}
	store.SetTravellerKeyring(ring)
	doors := partners.NewServiceDoors("", "")
	store.SetServiceDoors(doors)
	g := economy.ServiceGrant{Abilities: []string{"search", "book"}, LimitMinor: 50_000, Currency: "EUR"}
	_, challenge, _, err := store.ServiceGrantChallenge(ctx, ws, juno, "sandbox", g)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(devicekey.Message(challenge))
	sig, _ := ecdsa.SignASN1(rand.Reader, w.phone, sum[:])
	if _, err := store.GrantAgentService(ctx, ws, juno, "sandbox", g, &passkey.Assertion{DeviceID: "dev_" + ws, Challenge: challenge,
		Signature: base64.RawURLEncoding.EncodeToString(sig)}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []partners.ServiceQuery{
		{Kind: "events", FromDate: "2026-12-19", People: 2, Currency: "EUR"},
		{Kind: "tables", FromDate: "2026-12-19", People: 2, Currency: "EUR"},
	} {
		if _, err := store.SearchService(ctx, ws, juno, "sandbox", q); err != nil {
			t.Fatal(err)
		}
	}
	p, err := store.CreatePlan(ctx, ws, juno, "Concert night", 2)
	if err != nil {
		t.Fatal(err)
	}
	_, quartet, err := store.AddPlanOption(ctx, ws, juno, p.ID, "sandbox", "test_event-quartet_20261219", economy.PlanItemChosen) // €90.00, two seats
	if err != nil {
		t.Fatal(err)
	}
	_, bistro, err := store.AddPlanOption(ctx, ws, juno, p.ID, "sandbox", "test_table-bistro_20261219", economy.PlanItemChosen)
	if err != nil {
		t.Fatal(err)
	}
	var goers []string
	for _, name := range []string{"Juno", "Ada", "Bo"} {
		tr, err := store.AddTraveller(ctx, ws, economy.TravellerInput{GivenNames: name, Surname: "Marchetti"})
		if err != nil {
			t.Fatal(err)
		}
		goers = append(goers, tr.ID)
	}
	holds := func() int {
		t.Helper()
		var n int
		if err := w.pool.QueryRow(ctx, `SELECT count(*) FROM money_entries WHERE workspace_id = $1 AND kind = 'service_booking_hold'`, ws).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Tickets only in named people's names, and never beyond the seller's limit of two: refused before any hold.
	if _, err := store.BookPlanItem(ctx, ws, juno, p.ID, quartet.ID); !errors.Is(err, economy.ErrServiceBooking) ||
		!strings.Contains(err.Error(), "named people") {
		t.Fatalf("tickets for nobody named = %v, want refused for named people", err)
	}
	if _, err := store.BookPlanItemFor(ctx, ws, juno, p.ID, quartet.ID, goers); !errors.Is(err, economy.ErrServiceBooking) ||
		!strings.Contains(err.Error(), "at most 2 tickets") {
		t.Fatalf("three tickets where the seller sells two = %v, want refused", err)
	}
	if n := holds(); n != 0 {
		t.Fatalf("refused tickets held money %d times, want none", n)
	}

	b, err := store.BookPlanItemFor(ctx, ws, juno, p.ID, quartet.ID, goers[:2])
	if err != nil || b.Status != economy.BookingBooked {
		t.Fatalf("booking two seats = %+v %v, want booked", b, err)
	}
	got, err := store.GetPlan(ctx, ws, p.ID)
	if err != nil || got.Status != "draft" || len(got.Totals) != 1 || got.Totals[0].TotalMinor != 9000 {
		t.Fatalf("the plan with one of two chosen items booked = %+v %v, want draft with a €90.00 total", got, err)
	}
	for _, it := range got.Items {
		if want := map[string]string{quartet.ID: economy.PlanItemBooked, bistro.ID: economy.PlanItemChosen}[it.ID]; it.State != want {
			t.Fatalf("item %s is %s, want %s", it.Title, it.State, want)
		}
	}
	if _, err := store.SetPlanItemState(ctx, ws, p.ID, quartet.ID, economy.PlanItemOption); !errors.Is(err, economy.ErrPlan) {
		t.Fatalf("un-choosing a booked item = %v, want refused", err)
	}
	if _, err := store.BookPlanItemFor(ctx, ws, juno, p.ID, bistro.ID, goers[:1]); err != nil {
		t.Fatal(err)
	}
	if got, _ = store.GetPlan(ctx, ws, p.ID); got.Status != "booked" {
		t.Fatalf("every chosen item booked: the plan is %q, want booked", got.Status)
	}

	// Only the owner, signed in, reads the code and downloads the tickets.
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(workspaceIsolationMiddleware)
		mountPlanBookingRoutes(authed, store)
	})
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-ada", Scopes: []string{auth.ScopeKeys}}
	junoKey := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-b698-juno", Scopes: []string{auth.ScopeKeys}}
	other := &auth.AuthContext{WorkspaceID: w.other, AuthMethod: auth.MethodJWT, UserID: "user-eve", Scopes: []string{auth.ScopeKeys}}
	call := func(who *auth.AuthContext, path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	bookings := "/v1/workspaces/" + ws + "/plans/" + p.ID + "/bookings"
	rec := call(owner, bookings)
	var read struct {
		Bookings []economy.PlanBooking `json:"bookings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &read); rec.Code != http.StatusOK || err != nil || len(read.Bookings) != 2 ||
		rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("the owner's read = %d %s", rec.Code, rec.Body.String())
	}
	seats := read.Bookings[0]
	if seats.ItemID != quartet.ID {
		seats = read.Bookings[1]
	}
	code := seats.BookingCode
	if !strings.HasPrefix(code, "SBX-") || seats.ServiceName != "Sandbox test service" || len(seats.Tickets) != 2 ||
		seats.Tickets[0].Holder+seats.Tickets[1].Holder != "JunoAda" && seats.Tickets[0].Holder+seats.Tickets[1].Holder != "AdaJuno" {
		t.Fatalf("the seats as the owner reads them = %+v, want the code and one ticket for Juno and one for Ada", seats)
	}
	ticket := bookings + "/" + seats.ID + "/tickets/" + seats.Tickets[0].ID
	rec = call(owner, ticket)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/pdf" || !strings.HasPrefix(rec.Body.String(), "%PDF-") ||
		!strings.Contains(rec.Body.String(), code) || !strings.Contains(rec.Body.String(), "admits "+seats.Tickets[0].Holder+" Marchetti") {
		t.Fatalf("the ticket's download = %d %q %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	for _, path := range []string{bookings, ticket} {
		if rec := call(junoKey, path); rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), code) {
			t.Fatalf("Juno's key GET %s = %d %s, want 403", path, rec.Code, rec.Body.String())
		}
	}
	for _, path := range []string{"/v1/workspaces/" + w.other + "/plans/" + p.ID + "/bookings",
		"/v1/workspaces/" + w.other + "/plans/" + p.ID + "/bookings/" + seats.ID + "/tickets/" + seats.Tickets[0].ID} {
		if rec := call(other, path); rec.Code != http.StatusNotFound {
			t.Fatalf("another workspace GET %s = %d %s, want 404", path, rec.Code, rec.Body.String())
		}
	}

	// Sealed at rest, and nowhere an agent or the public reads.
	var rows string
	if err := w.pool.QueryRow(ctx, `SELECT (SELECT string_agg(row_to_json(b)::text, ' ') FROM service_bookings b WHERE workspace_id = $1) ||
		(SELECT string_agg(row_to_json(t)::text, ' ') FROM booking_tickets t WHERE workspace_id = $1)`, ws).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	share, err := store.SharePlan(ctx, ws, p.ID, "user-ada", economy.PlanShareFields{Prices: true, Who: true})
	if err != nil {
		t.Fatal(err)
	}
	public, err := store.PublicPlanShare(ctx, share.Token)
	if err != nil {
		t.Fatal(err)
	}
	// B69.47: once every chosen item is booked, the public read says the plan is booked.
	if raw, _ := json.Marshal(public); !strings.Contains(string(raw), `"status":"booked"`) {
		t.Fatalf("a booked plan's public read = %s, want status booked", raw)
	}
	page, err := store.ThreadTimeline(ctx, ws, juno, "owner", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	plans, err := store.Plans(ctx, ws, juno)
	if err != nil {
		t.Fatal(err)
	}
	for what, v := range map[string]any{"the database": rows, "the booking service_book answered": b, "plan_get": plans,
		"the thread": page, "the public page": public} {
		raw, _ := json.Marshal(v)
		if s, ok := v.(string); ok {
			raw = []byte(s)
		}
		if strings.Contains(string(raw), code) || strings.Contains(string(raw), "admits") {
			t.Fatalf("%s holds the booking code or a ticket: %s", what, raw)
		}
	}
	var cards []*economy.ThreadBooking
	for _, it := range page.Items {
		if it.Kind == economy.ThreadItemBooking {
			cards = append(cards, it.Booking)
		}
	}
	if len(cards) != 2 || cards[1].ServiceName != "Sandbox test service" || cards[1].PlanStatus != "booked" || cards[0].PlanTitle != "Concert night" {
		t.Fatalf("the thread's bookings = %+v, want two naming the service, in the booked plan", cards)
	}

	// A code kept in the clear before B69.8 is sealed, and still read by the owner.
	if _, err := w.pool.Exec(ctx, `UPDATE service_bookings SET booking_code = 'SBX-LEGACY01', code_sealed = NULL WHERE id = $1`, seats.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := store.SealBookingCodes(ctx); err != nil || n != 1 {
		t.Fatalf("sealing the old codes = %d %v, want 1", n, err)
	}
	if after, err := store.PlanBookings(ctx, ws, p.ID); err != nil || (after[0].BookingCode != "SBX-LEGACY01" && after[1].BookingCode != "SBX-LEGACY01") {
		t.Fatalf("the old code after sealing = %+v %v", after, err)
	}
	var clear int
	if err := w.pool.QueryRow(ctx, `SELECT count(*) FROM service_bookings WHERE workspace_id = $1 AND booking_code <> ''`, ws).Scan(&clear); err != nil || clear != 0 {
		t.Fatalf("codes in the clear = %d %v, want 0", clear, err)
	}
}
