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
	"github.com/talyvor/lens/internal/partners"
)

// B69.3 — plans and their items. Mounted behind workspaceIsolationMiddleware as main.go mounts it. Juno searches the
// Sandbox test service and makes a plan for three of three items over two days: the owner reads its total and the price
// for each person (rounded up), shortlists, compares, removes and renames; an agent adds only references its own search
// answered; another agent's key is 403 and another workspace 404; Juno's thread shows the plan and its options.
func TestB693_PlansAndTheirItems(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b693"
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetServiceDoors(partners.NewServiceDoors("", ""))
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(workspaceIsolationMiddleware)
		mountAgentPlanRoutes(authed, store)
	})
	juno, err := store.CreateAgent(ctx, ws, "Juno", "user-ada")
	if err != nil {
		t.Fatal(err)
	}
	bo, err := store.CreateAgent(ctx, ws, "Bo", "user-ada")
	if err != nil {
		t.Fatal(err)
	}
	for agent, key := range map[string]string{juno.ID: "key-b693-juno", bo.ID: "key-b693-bo"} {
		if err := store.AttachAgentKey(ctx, ws, agent, key); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GrantAgentService(ctx, ws, agent, "sandbox", economy.ServiceGrant{Abilities: []string{"search"}, LimitMinor: 90000, Currency: "GBP"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-ada", Scopes: []string{auth.ScopeKeys}}
	junoKey := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-b693-juno"}
	boKey := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-b693-bo"}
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

	// Juno searches a stay for two nights, a concert and a table for three, the day after.
	refs := map[string]string{}
	for _, q := range []partners.ServiceQuery{
		{Kind: "stays", Where: "Lisbon", FromDate: "2026-12-18", ToDate: "2026-12-20", People: 3},
		{Kind: "events", FromDate: "2026-12-19", People: 3},
		{Kind: "tables", FromDate: "2026-12-19", People: 3},
	} {
		res, err := store.SearchService(ctx, ws, juno.ID, "sandbox", q)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range res.Options {
			refs[o.Title] = o.Ref
		}
	}
	stay, garden := refs["Harbour Rooms, double room with breakfast"], refs["Garden Lofts, studio flat"]
	quartet, bistro := refs["String quartet, stalls seat"], refs["Bistro, table for the party at 19:30"]

	plan, err := store.CreatePlan(ctx, ws, juno.ID, "Lisbon for three", 3)
	if err != nil {
		t.Fatal(err)
	}
	// An agent adds only references its own search answered: a made-up one, and Bo with Juno's, are refused; Bo cannot
	// add to Juno's plan at all.
	if _, _, err := store.AddPlanOption(ctx, ws, juno.ID, plan.ID, "sandbox", "test_stay-made-up_20261218", ""); !errors.Is(err, economy.ErrPlanOption) {
		t.Fatalf("a reference no search answered = %v, want ErrPlanOption", err)
	}
	boPlan, err := store.CreatePlan(ctx, ws, bo.ID, "Bo's plan", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.AddPlanOption(ctx, ws, bo.ID, boPlan.ID, "sandbox", stay, ""); !errors.Is(err, economy.ErrPlanOption) {
		t.Fatalf("Bo adding the stay Juno's search answered = %v, want ErrPlanOption", err)
	}
	if _, _, err := store.AddPlanOption(ctx, ws, bo.ID, plan.ID, "sandbox", stay, ""); !errors.Is(err, economy.ErrPlanNotYours) {
		t.Fatalf("Bo adding to Juno's plan = %v, want ErrPlanNotYours", err)
	}
	for _, ref := range []string{stay, quartet, bistro} {
		if _, _, err := store.AddPlanOption(ctx, ws, juno.ID, plan.ID, "sandbox", ref, economy.PlanItemChosen); err != nil {
			t.Fatalf("Juno adding %s: %v", ref, err)
		}
	}
	_, gardenItem, err := store.AddPlanOption(ctx, ws, juno.ID, plan.ID, "sandbox", garden, "")
	if err != nil {
		t.Fatal(err)
	}

	// The owner reads it: three chosen items over two days, the stay's 28400 and three seats at 4500 make 41900, and
	// each of the three pays 13967 (41900 / 3 rounded up); the option not chosen is in no total.
	path := "/v1/workspaces/" + ws + "/plans/" + plan.ID
	code, got := call(owner, http.MethodGet, path, "")
	if code != http.StatusOK {
		t.Fatalf("the owner reading the plan = %d %v", code, got)
	}
	totals, _ := json.Marshal(got["totals"])
	days, _ := json.Marshal(got["days"])
	if string(totals) != `[{"currency":"GBP","each_person_minor":13967,"items":3,"total_minor":41900}]` ||
		string(days) != `["2026-12-18","2026-12-19"]` || len(got["items"].([]any)) != 4 {
		t.Fatalf("the plan = totals %s days %s items %d, want 41900, 13967 each, over two days", totals, days, len(got["items"].([]any)))
	}
	var stayItem string
	for _, it := range got["items"].([]any) {
		if m := it.(map[string]any); m["ref"] == stay {
			stayItem = m["id"].(string)
		}
	}

	// The owner shortlists the other stay, compares the two, removes it and renames the plan.
	if code, out := call(owner, http.MethodPatch, path+"/items/"+gardenItem.ID, `{"state":"shortlisted"}`); code != http.StatusOK {
		t.Fatalf("shortlisting = %d %v", code, out)
	}
	code, cmp := call(owner, http.MethodGet, path+"/compare?a="+stayItem+"&b="+gardenItem.ID, "")
	if code != http.StatusOK || cmp["cheaper"] != "b" || cmp["difference_minor"] != float64(23600-28400) ||
		cmp["b"].(map[string]any)["state"] != "shortlisted" {
		t.Fatalf("comparing the two stays = %d %v, want the garden 4800 cheaper", code, cmp)
	}
	if code, out := call(owner, http.MethodDelete, path+"/items/"+gardenItem.ID, ""); code != http.StatusOK || len(out["items"].([]any)) != 3 {
		t.Fatalf("removing the garden = %d %v, want 3 items left", code, out)
	}
	if code, out := call(owner, http.MethodPatch, path, `{"title":"Lisbon, the three of us"}`); code != http.StatusOK || out["title"] != "Lisbon, the three of us" {
		t.Fatalf("renaming = %d %v", code, out)
	}

	// Juno's key reads its own plan and changes nothing; Bo's key is 403 on it and lists only Bo's.
	if code, out := call(junoKey, http.MethodGet, path, ""); code != http.StatusOK || out["id"] != plan.ID {
		t.Fatalf("Juno's key reading its plan = %d %v", code, out)
	}
	if code, out := call(junoKey, http.MethodPatch, path, `{"title":"mine"}`); code != http.StatusForbidden {
		t.Fatalf("Juno's key renaming = %d %v, want 403", code, out)
	}
	for _, p := range []string{path, path + "/compare?a=" + stayItem + "&b=" + stayItem} {
		if code, out := call(boKey, http.MethodGet, p, ""); code != http.StatusForbidden {
			t.Fatalf("Bo's key reading Juno's plan at %s = %d %v, want 403", p, code, out)
		}
	}
	if code, out := call(boKey, http.MethodGet, "/v1/workspaces/"+ws+"/plans", ""); code != http.StatusOK || len(out["plans"].([]any)) != 1 ||
		out["plans"].([]any)[0].(map[string]any)["id"] != boPlan.ID {
		t.Fatalf("Bo's key listing = %d %v, want Bo's plan only", code, out)
	}
	if code, out := call(owner, http.MethodGet, "/v1/workspaces/"+ws+"/plans", ""); code != http.StatusOK || len(out["plans"].([]any)) != 2 {
		t.Fatalf("the owner listing = %d %v, want both agents' plans", code, out)
	}

	// Another workspace's owner: 404.
	other := &auth.AuthContext{WorkspaceID: "ws-b693-other", AuthMethod: auth.MethodJWT, UserID: "user-eve", Scopes: []string{auth.ScopeKeys}}
	if code, out := call(other, http.MethodGet, "/v1/workspaces/ws-b693-other/plans/"+plan.ID, ""); code != http.StatusNotFound {
		t.Fatalf("another workspace reading the plan = %d %v, want 404", code, out)
	}

	// Juno's thread shows the plan as it is now and the options Juno added, from Lens's records.
	page, err := store.ThreadTimeline(ctx, ws, juno.ID, "user-ada", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	var plans, options int
	for _, it := range page.Items {
		switch it.Kind {
		case economy.ThreadItemPlan:
			plans++
			if it.Plan.Title != "Lisbon, the three of us" || len(it.Plan.Items) != 3 || it.Plan.Totals[0].EachPersonMinor != 13967 {
				t.Fatalf("the thread's plan = %+v", it.Plan)
			}
		case economy.ThreadItemOption:
			options++
			if it.Option.PlanID != plan.ID || it.Option.Item.Source != "Sandbox test service" {
				t.Fatalf("the thread's option = %+v", it.Option)
			}
		}
	}
	if plans != 1 || options != 3 {
		t.Fatalf("Juno's thread = %d plans and %d options, want 1 and 3", plans, options)
	}
}
