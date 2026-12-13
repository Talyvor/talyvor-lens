package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/partners"
)

// b697Door is the Sandbox test service, keeping what each booking call carried; echo makes it refuse, answering back
// what it was sent.
type b697Door struct {
	*partners.TestServiceProvider
	mu   sync.Mutex
	got  []partners.ServiceBookingRequest
	echo bool
}

func (d *b697Door) Book(ctx context.Context, r partners.ServiceBookingRequest) (partners.ServiceBooking, error) {
	d.mu.Lock()
	d.got = append(d.got, r)
	d.mu.Unlock()
	if d.echo && len(r.Travellers) > 0 {
		t := r.Travellers[0]
		return partners.ServiceBooking{}, fmt.Errorf("%w: passport %s for %s %s (born %s) does not match", partners.ErrServiceBookingRefused,
			t.PassportNumber, t.GivenNames, strings.ToUpper(t.Surname), t.DateOfBirth)
	}
	return d.TestServiceProvider.Book(ctx, r)
}

// lockedLog is a log every slog line goes to for the length of a test.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// b697Secrets is every detail of Juno's traveller that must never leave the locked store but for the service.
var b697Secrets = []string{"Marchetti-Lind", "1991-03-17", "MDA", "XK48213742", "2031-08-30", "SKY-7731904"}

// B69.7 on real Postgres — the owner keeps a traveller: the details are ciphertext at rest and read back masked
// ("Passport on file, ends 42", every detail "On file"); no key, an agent's own included, reaches them, and another
// workspace finds none. A booking for them carries the details to the service, and nothing it answers holds one, even
// when the service echoes them back in a refusal. "Who received them" records the service, the plan and the first
// name. Deleting the traveller deletes the details. No log line prints a detail.
func TestB697_TravellerDetailsLockedAndSentOnlyAtBooking(t *testing.T) {
	logs := &lockedLog{}
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(was) })

	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b697"
	store := economy.NewDualTokenStore(nil, pool, nil)
	kek := make([]byte, envelope.KEKLen)
	_, _ = rand.Read(kek)
	ring, err := envelope.NewKeyring(kek)
	if err != nil {
		t.Fatal(err)
	}
	store.SetTravellerKeyring(ring)
	door := &b697Door{TestServiceProvider: &partners.TestServiceProvider{}}
	doors := partners.NewServiceDoors("", "")
	doors.Open("sandbox", door, true)
	store.SetServiceDoors(doors)
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(workspaceIsolationMiddleware)
		mountTravellerRoutes(authed, store)
	})

	juno, err := store.CreateAgent(ctx, ws, "Juno", "user-ada")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, ws, juno.ID, "key-b697-juno"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GrantAgentService(ctx, ws, juno.ID, "sandbox", economy.ServiceGrant{Abilities: []string{"search", "book"}, LimitMinor: 50000, Currency: "GBP"}, nil); err != nil {
		t.Fatal(err)
	}
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-ada", Scopes: []string{auth.ScopeKeys}}
	junoKey := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-b697-juno", Scopes: []string{auth.ScopeKeys}}
	other := &auth.AuthContext{WorkspaceID: "ws-b697-other", AuthMethod: auth.MethodJWT, UserID: "user-eve", Scopes: []string{auth.ScopeKeys}}
	call := func(who *auth.AuthContext, method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	holdsNone := func(what, text string) {
		t.Helper()
		for _, s := range b697Secrets {
			if strings.Contains(strings.ToLower(text), strings.ToLower(s)) {
				t.Fatalf("%s holds the detail %q: %s", what, s, text)
			}
		}
	}
	travellers := "/v1/workspaces/" + ws + "/travellers"
	const junoDetails = `{"given_names":"Juno Ada","surname":"Marchetti-Lind","date_of_birth":"1991-03-17","nationality":"mda",
		"passport_number":"XK 4821 3742","passport_expiry":"2031-08-30","loyalty":[{"programme":"Sky Club","number":"SKY-7731904"}]}`

	// Only the owner, signed in, keeps travellers: Juno's own key is 403 for every route.
	for _, m := range []struct{ method, path, body string }{
		{http.MethodPost, travellers, junoDetails}, {http.MethodGet, travellers, ""}, {http.MethodGet, "/v1/workspaces/" + ws + "/traveller-sends", ""},
	} {
		if code, body := call(junoKey, m.method, m.path, m.body); code != http.StatusForbidden {
			t.Fatalf("Juno's key %s %s = %d %s, want 403", m.method, m.path, code, body)
		}
	}
	// A refused body names the field, never what was in it.
	for _, bad := range []string{
		`{"given_names":"Juno","surname":"Marchetti-Lind","passport_number":"XK48213742"}`,
		`{"given_names":"Juno","surname":"Marchetti-Lind","date_of_birth":"1991-03-17","passport_number":"XK48213742","passport_expiry":"2031-08-30","ssn":"MDA"}`,
		`{"given_names":"Juno","surname":"Marchetti-Lind","date_of_birth":"1991-03-17x"}`,
	} {
		code, body := call(owner, http.MethodPost, travellers, bad)
		if code != http.StatusBadRequest {
			t.Fatalf("a wrong traveller = %d %s, want 400", code, body)
		}
		holdsNone("a refusal", body)
	}

	code, body := call(owner, http.MethodPost, travellers, junoDetails)
	var kept economy.Traveller
	if err := json.Unmarshal([]byte(body), &kept); code != http.StatusCreated || err != nil {
		t.Fatalf("keeping Juno = %d %s", code, body)
	}
	holdsNone("the answer to keeping Juno", body)
	if kept.FirstName != "Juno" || kept.Passport != "Passport on file, ends 42" || len(kept.Fields) != 6 {
		t.Fatalf("Juno kept = %+v, want Juno, passport ending 42 and six details on file", kept)
	}
	for f, v := range kept.Fields {
		if v != economy.TravellerOnFile {
			t.Fatalf("detail %s reads %q, want %q", f, v, economy.TravellerOnFile)
		}
	}
	code, body = call(owner, http.MethodGet, travellers, "")
	if code != http.StatusOK || !strings.Contains(body, kept.ID) || !strings.Contains(body, "Passport on file, ends 42") {
		t.Fatalf("the owner's list = %d %s", code, body)
	}
	holdsNone("the owner's list", body)

	// Ciphertext at rest: the whole row holds no detail.
	var row string
	if err := pool.QueryRow(ctx, `SELECT row_to_json(t)::text FROM travellers t WHERE id = $1`, kept.ID).Scan(&row); err != nil {
		t.Fatal(err)
	}
	holdsNone("the travellers row", row)
	if !strings.Contains(row, "Ciphertext") {
		t.Fatalf("the travellers row = %s, want its sealed details", row)
	}

	// Another workspace finds none of them.
	if code, body := call(other, http.MethodGet, "/v1/workspaces/ws-b697-other/travellers", ""); code != http.StatusOK || strings.Contains(body, kept.ID) {
		t.Fatalf("another workspace's list = %d %s", code, body)
	}
	if code, _ := call(other, http.MethodDelete, "/v1/workspaces/ws-b697-other/travellers/"+kept.ID, ""); code != http.StatusNotFound {
		t.Fatalf("another workspace deleting Juno = %d, want 404", code)
	}

	// The agent reads only the first name and "on file".
	seen, err := store.AgentTravellers(ctx, ws, juno.ID)
	if err != nil || len(seen) != 1 || seen[0].ID != kept.ID || seen[0].FirstName != "Juno" || seen[0].Details != "on file" {
		t.Fatalf("Juno's view = %+v (%v)", seen, err)
	}

	// A booking for Juno carries the details to the service, and nothing it answers holds one.
	planWithTable := func(title string) (string, string) {
		t.Helper()
		if _, err := store.SearchService(ctx, ws, juno.ID, "sandbox", partners.ServiceQuery{Kind: "tables", FromDate: "2026-12-19"}); err != nil {
			t.Fatal(err)
		}
		p, err := store.CreatePlan(ctx, ws, juno.ID, title, 1)
		if err != nil {
			t.Fatal(err)
		}
		_, it, err := store.AddPlanOption(ctx, ws, juno.ID, p.ID, "sandbox", "test_table-bistro_20261219", economy.PlanItemChosen)
		if err != nil {
			t.Fatal(err)
		}
		return p.ID, it.ID
	}
	if _, err := store.BookPlanItemFor(ctx, ws, juno.ID, "nope", "1", []string{"trv_nobody"}); err == nil {
		t.Fatal("a booking for no traveller of the workspace was not refused")
	}
	plan, item := planWithTable("Dinner in Lisbon")
	if _, err := store.BookPlanItemFor(ctx, ws, juno.ID, plan, item, []string{"trv_nobody"}); !errors.Is(err, economy.ErrTravellerNotFound) {
		t.Fatalf("booking for a traveller not kept = %v, want ErrTravellerNotFound", err)
	}
	b, err := store.BookPlanItemFor(ctx, ws, juno.ID, plan, item, []string{kept.ID})
	if err != nil || b.Status != economy.BookingBooked {
		t.Fatalf("booking for Juno = %+v (%v), want booked", b, err)
	}
	sent := door.got[len(door.got)-1]
	want := partners.TravellerDetails{GivenNames: "Juno Ada", Surname: "Marchetti-Lind", DateOfBirth: "1991-03-17", Nationality: "MDA",
		PassportNumber: "XK48213742", PassportExpiry: "2031-08-30", Loyalty: []partners.LoyaltyNumber{{Programme: "Sky Club", Number: "SKY-7731904"}}}
	if len(sent.Travellers) != 1 || fmt.Sprint(sent.Travellers[0].Values()) != fmt.Sprint(want.Values()) || sent.Travellers[0].Nationality != "MDA" {
		t.Fatalf("the service was sent %d travellers, want Juno's details", len(sent.Travellers))
	}
	out, _ := json.Marshal(b)
	holdsNone("the booking", string(out))
	holdsNone("the travellers printed", fmt.Sprintf("%v %+v %#v %s", sent, sent, sent, sent.Travellers))

	// A service that refuses, answering back what it was sent: none of it is kept or shown.
	door.echo = true
	plan2, item2 := planWithTable("Dinner in Porto")
	b, err = store.BookPlanItemFor(ctx, ws, juno.ID, plan2, item2, []string{kept.ID})
	if err == nil || b.Status != economy.BookingFailed {
		t.Fatalf("a refused booking = %+v (%v), want failed", b, err)
	}
	holdsNone("the refusal", err.Error())
	out, _ = json.Marshal(b)
	holdsNone("the refused booking", string(out))
	if err := pool.QueryRow(ctx, `SELECT string_agg(row_to_json(s)::text, ' ') FROM service_bookings s WHERE workspace_id = $1`, ws).Scan(&row); err != nil {
		t.Fatal(err)
	}
	holdsNone("the bookings' rows", row)

	// While the owner is asked to approve a booking, who it is for is locked: the approval covers those travellers.
	if _, err := pool.Exec(ctx, `UPDATE service_bookings SET status = 'awaiting_approval' WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BookPlanItemFor(ctx, ws, juno.ID, plan2, item2, []string{}); !errors.Is(err, economy.ErrServiceBooking) {
		t.Fatalf("changing the travellers of a booking awaiting approval = %v, want refused", err)
	}
	var still []string
	if err := pool.QueryRow(ctx, `SELECT traveller_ids FROM service_bookings WHERE id = $1`, b.ID).Scan(&still); err != nil || len(still) != 1 || still[0] != kept.ID {
		t.Fatalf("the travellers of the booking awaiting approval = %v (%v), want Juno's unchanged", still, err)
	}

	// Who received them: the service, the plan, the first name, when; only the owner reads it.
	code, body = call(owner, http.MethodGet, "/v1/workspaces/"+ws+"/traveller-sends", "")
	var sends struct {
		Sends []economy.TravellerSend `json:"sends"`
	}
	if err := json.Unmarshal([]byte(body), &sends); code != http.StatusOK || err != nil || len(sends.Sends) != 2 {
		t.Fatalf("who received them = %d %s, want two sends", code, body)
	}
	if s := sends.Sends[1]; s.Traveller != "Juno" || s.Service != "Sandbox test service" || s.Plan != "Dinner in Lisbon" || s.PlanID != plan || s.SentAt.IsZero() {
		t.Fatalf("the first send = %+v", s)
	}
	holdsNone("who received them", body)
	if err := pool.QueryRow(ctx, `SELECT string_agg(row_to_json(s)::text, ' ') FROM traveller_sends s`).Scan(&row); err != nil {
		t.Fatal(err)
	}
	holdsNone("the sends' rows", row)

	// Deleting Juno deletes the details; who received them stays.
	if code, body := call(owner, http.MethodDelete, travellers+"/"+kept.ID, ""); code != http.StatusNoContent {
		t.Fatalf("deleting Juno = %d %s", code, body)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM travellers WHERE id = $1`, kept.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("Juno's row after the delete: %d (%v)", n, err)
	}
	if code, body := call(owner, http.MethodGet, "/v1/workspaces/"+ws+"/traveller-sends", ""); code != http.StatusOK || strings.Count(body, `"traveller":"Juno"`) != 2 {
		t.Fatalf("who received them after the delete = %d %s", code, body)
	}

	// No log line printed a detail, while every path above logged what it does.
	holdsNone("the log", logs.String())
	if !strings.Contains(logs.String(), "travellers: kept") {
		t.Fatalf("the log caught nothing, so it proves nothing: %s", logs.String())
	}
}
