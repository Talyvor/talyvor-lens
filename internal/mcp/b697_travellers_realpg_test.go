package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/partners"
)

// b697Door is the Sandbox test service, keeping the travellers each booking call carried.
type b697Door struct {
	*partners.TestServiceProvider
	mu  sync.Mutex
	got [][]partners.TravellerDetails
}

func (d *b697Door) Book(ctx context.Context, r partners.ServiceBookingRequest) (partners.ServiceBooking, error) {
	d.mu.Lock()
	d.got = append(d.got, r.Travellers)
	d.mu.Unlock()
	return d.TestServiceProvider.Book(ctx, r)
}

type b697Log struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *b697Log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// B69.7 — from an agent's own key: travellers_list shows Juno only the first name and "on file"; service_book for that
// traveller carries the details to the service, and no tool result, and no log line, holds one.
func TestB697_TravellersFromAnAgentsOwnKey(t *testing.T) {
	logs := &b697Log{}
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(was) })

	pool := savingsTestPool(t)
	ctx := context.Background()
	const ws = "ws-b697-mcp"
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
	srv := newServer(pool, nil, nil, nil, nil, "test")
	srv.SetAgentBank(store)
	srv.SetThreads(store)
	a, err := store.CreateAgent(ctx, ws, "Juno", "owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, ws, a.ID, "key-b697-juno"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GrantAgentService(ctx, ws, a.ID, "sandbox", economy.ServiceGrant{Abilities: []string{"search", "book"}, LimitMinor: 50000, Currency: "GBP"}, nil); err != nil {
		t.Fatal(err)
	}
	trv, err := store.AddTraveller(ctx, ws, economy.TravellerInput{GivenNames: "Ines", Surname: "Vasquez-Orlov", DateOfBirth: "1988-11-04",
		Nationality: "PRT", PassportNumber: "CB7719354", PassportExpiry: "2030-02-14"})
	if err != nil {
		t.Fatal(err)
	}
	secrets := []string{"Vasquez-Orlov", "1988-11-04", "PRT", "CB7719354", "2030-02-14"}
	holdsNone := func(what, text string) {
		t.Helper()
		for _, s := range secrets {
			if strings.Contains(strings.ToLower(text), strings.ToLower(s)) {
				t.Fatalf("%s holds the detail %q: %s", what, s, text)
			}
		}
	}
	call := func(tool, args string) (string, bool) {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{APIKeyID: "key-b697-juno", WorkspaceID: ws}))
		w := httptest.NewRecorder()
		srv.HandleRPC(w, req)
		holdsNone(tool+"'s answer", w.Body.String())
		var rpc struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &rpc); err != nil || len(rpc.Result.Content) != 1 {
			t.Fatalf("%s answered %s", tool, w.Body.String())
		}
		return rpc.Result.Content[0].Text, rpc.Result.IsError
	}

	text, isError := call("travellers_list", `{}`)
	var list struct {
		Travellers []map[string]string `json:"travellers"`
	}
	if err := json.Unmarshal([]byte(text), &list); isError || err != nil || len(list.Travellers) != 1 ||
		len(list.Travellers[0]) != 3 || list.Travellers[0]["id"] != trv.ID || list.Travellers[0]["first_name"] != "Ines" || list.Travellers[0]["details"] != "on file" {
		t.Fatalf("travellers_list = %q, want Ines's id, first name and \"on file\" only", text)
	}

	if _, isError := call("service_search", `{"service":"sandbox","kind":"tables","from_date":"2026-12-19"}`); isError {
		t.Fatal("the search was refused")
	}
	p, err := store.CreatePlan(ctx, ws, a.ID, "Dinner", 1)
	if err != nil {
		t.Fatal(err)
	}
	_, it, err := store.AddPlanOption(ctx, ws, a.ID, p.ID, "sandbox", "test_table-bistro_20261219", economy.PlanItemChosen)
	if err != nil {
		t.Fatal(err)
	}
	if text, isError := call("service_book", `{"plan":"`+p.ID+`","item":"`+it.ID+`","travellers":["trv_nobody"]}`); !isError || !strings.Contains(text, "travellers_list") {
		t.Fatalf("booking for a traveller not kept = %q, want a refusal pointing to travellers_list", text)
	}
	text, isError = call("service_book", `{"plan":"`+p.ID+`","item":"`+it.ID+`","travellers":["`+trv.ID+`"]}`)
	if isError || !strings.Contains(text, `"booked"`) {
		t.Fatalf("booking for Ines = %q, want booked", text)
	}
	if len(door.got) != 1 || len(door.got[0]) != 1 || door.got[0][0].PassportNumber != "CB7719354" || door.got[0][0].Surname != "Vasquez-Orlov" {
		t.Fatalf("the service was sent %d calls, want one carrying Ines's details", len(door.got))
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	holdsNone("the log", logs.buf.String())
}
