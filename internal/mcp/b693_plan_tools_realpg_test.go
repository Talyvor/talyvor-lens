package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/partners"
)

// B69.3 — plan_create, plan_add_option and plan_get, from an agent's own key: it makes a plan, adds an option only by a
// reference its own service_search answered, reads its own plan with its total, and is refused another agent's.
func TestB693_AnAgentPlansFromItsOwnSearches(t *testing.T) {
	pool := savingsTestPool(t)
	ctx := context.Background()
	const ws = "ws-b693-mcp"
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetServiceDoors(partners.NewServiceDoors("", ""))
	srv := newServer(pool, nil, nil, nil, nil, "test")
	srv.SetAgentBank(store)
	srv.SetThreads(store)
	keys := map[string]string{}
	for _, name := range []string{"Juno", "Bo"} {
		a, err := store.CreateAgent(ctx, ws, name, "owner")
		if err != nil {
			t.Fatal(err)
		}
		keys[name] = "key-b693-" + name
		if err := store.AttachAgentKey(ctx, ws, a.ID, keys[name]); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GrantAgentService(ctx, ws, a.ID, "sandbox", economy.ServiceGrant{Abilities: []string{"search"}, LimitMinor: 50000, Currency: "GBP"}, nil); err != nil {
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

	text, isError := call("Juno", "plan_create", `{"title":"Dinner for two","people":2}`)
	var plan economy.Plan
	if err := json.Unmarshal([]byte(text), &plan); isError || err != nil || plan.ID == "" || plan.People != 2 {
		t.Fatalf("plan_create = %q (%v)", text, err)
	}
	add := `{"plan":"` + plan.ID + `","service":"sandbox","ref":"test_event-quartet_20261219","state":"chosen"}`
	if text, isError := call("Juno", "plan_add_option", add); !isError || !strings.Contains(text, "your own search") {
		t.Fatalf("adding before any search = %q, want a refusal", text)
	}
	if _, isError := call("Juno", "service_search", `{"service":"sandbox","kind":"events","from_date":"2026-12-19","people":2}`); isError {
		t.Fatal("Juno's search was refused")
	}
	if text, isError := call("Juno", "plan_add_option", add); isError {
		t.Fatalf("adding the quartet Juno's search answered = %q", text)
	}
	text, isError = call("Juno", "plan_get", `{"plan":"`+plan.ID+`"}`)
	if err := json.Unmarshal([]byte(text), &plan); isError || err != nil || len(plan.Items) != 1 || len(plan.Totals) != 1 ||
		plan.Totals[0].TotalMinor != 9000 || plan.Totals[0].EachPersonMinor != 4500 {
		t.Fatalf("plan_get = %q (%v), want the quartet's 9000, 4500 each", text, err)
	}
	if text, isError := call("Bo", "plan_get", `{"plan":"`+plan.ID+`"}`); !isError || !strings.Contains(text, "another agent's") {
		t.Fatalf("Bo reading Juno's plan = %q, want a refusal", text)
	}
}
