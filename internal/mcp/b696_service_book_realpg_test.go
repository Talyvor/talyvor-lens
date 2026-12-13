package mcp

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/partners"
)

// B69.6 — service_book from an agent's own key: Juno, given search and book, books the table chosen in its own plan
// (free to hold, so no money moves); Bo, given search only, is refused book, and is refused Juno's plan, to book or to
// ask a yes for (B69.9).
func TestB696_ServiceBookFromAnAgentsOwnKey(t *testing.T) {
	pool := savingsTestPool(t)
	ctx := context.Background()
	const ws = "ws-b696-mcp"
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetServiceDoors(partners.NewServiceDoors("", ""))
	kek := make([]byte, envelope.KEKLen) // B69.8: a booking's code is kept sealed
	_, _ = rand.Read(kek)
	ring, err := envelope.NewKeyring(kek)
	if err != nil {
		t.Fatal(err)
	}
	store.SetTravellerKeyring(ring)
	srv := newServer(pool, nil, nil, nil, nil, "test")
	srv.SetAgentBank(store)
	srv.SetThreads(store)
	keys, ids := map[string]string{}, map[string]string{}
	for name, abilities := range map[string][]string{"Juno": {"search", "book"}, "Bo": {"search"}} {
		a, err := store.CreateAgent(ctx, ws, name, "owner")
		if err != nil {
			t.Fatal(err)
		}
		keys[name], ids[name] = "key-b696-"+name, a.ID
		if err := store.AttachAgentKey(ctx, ws, a.ID, keys[name]); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GrantAgentService(ctx, ws, a.ID, "sandbox", economy.ServiceGrant{Abilities: abilities, LimitMinor: 50000, Currency: "GBP"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	call := func(who, tool, args string) (text string, isError bool) {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{APIKeyID: keys[who], WorkspaceID: ws}))
		w := httptest.NewRecorder()
		srv.HandleRPC(w, req)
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
	planWithTable := func(who string) (planID, itemID string) {
		t.Helper()
		if _, isError := call(who, "service_search", `{"service":"sandbox","kind":"tables","from_date":"2026-12-19"}`); isError {
			t.Fatalf("%s's search was refused", who)
		}
		p, err := store.CreatePlan(ctx, ws, ids[who], "Dinner", 2)
		if err != nil {
			t.Fatal(err)
		}
		_, it, err := store.AddPlanOption(ctx, ws, ids[who], p.ID, "sandbox", "test_table-bistro_20261219", economy.PlanItemChosen)
		if err != nil {
			t.Fatal(err)
		}
		return p.ID, it.ID
	}

	plan, item := planWithTable("Juno")
	text, isError := call("Juno", "service_book", `{"plan":"`+plan+`","item":"`+item+`"}`)
	var out struct {
		Booking economy.ServiceBooking `json:"booking"`
	}
	if err := json.Unmarshal([]byte(text), &out); isError || err != nil || out.Booking.Status != economy.BookingBooked ||
		out.Booking.ServiceName != "Sandbox test service" || strings.Contains(text, "SBX-") {
		t.Fatalf("Juno booking its table = %q (%v), want booked, naming the service and without the service's code", text, err)
	}
	if text, isError := call("Bo", "service_book", `{"plan":"`+plan+`","item":"`+item+`"}`); !isError || !strings.Contains(text, "another agent's") {
		t.Fatalf("Bo booking Juno's plan = %q, want a refusal", text)
	}
	// B69.9: one agent's key never asks the owner about another agent's plan.
	if text, isError := call("Bo", "plan_request_approval", `{"plan":"`+plan+`"}`); !isError || !strings.Contains(text, "another agent's") {
		t.Fatalf("Bo asking for a yes on Juno's plan = %q, want a refusal", text)
	}
	boPlan, boItem := planWithTable("Bo")
	if text, isError := call("Bo", "service_book", `{"plan":"`+boPlan+`","item":"`+boItem+`"}`); !isError || !strings.Contains(text, "not given") {
		t.Fatalf("Bo booking without the book ability = %q, want a refusal", text)
	}
}
