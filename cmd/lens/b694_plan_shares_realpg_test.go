package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/partners"
)

// B69.4 — share a plan by link, and the public plan page's read. Mounted as main.go mounts them: the owner's routes
// behind workspaceIsolationMiddleware, the page with no credential at all. Juno's plan of a stay and a concert is
// shared without prices or names, then with both, then switched off: the page shows only what the owner chose, never
// a service's reference, the workspace, the agent, a payment or any id, and once off answers 404 with nothing else.
func TestB694_ShareAPlanByLink(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b694"
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetServiceDoors(partners.NewServiceDoors("", ""))
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(workspaceIsolationMiddleware)
		mountPlanShareRoutes(authed, store)
	})
	r.Get("/v1/public/plan-shares/{token}", publicPlanShareHandler(store))

	juno, err := store.CreateAgent(ctx, ws, "Juno", "user-ada")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, ws, juno.ID, "key-b694-juno"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GrantAgentService(ctx, ws, juno.ID, "sandbox", economy.ServiceGrant{Abilities: []string{"search"}, LimitMinor: 90000, Currency: "GBP"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO chat_profiles (id, user_id, workspace_id, handle, handle_key, name)
		VALUES ('cp_b694ada', 'user-ada', $1, 'ada.b694', 'adab694', 'Ada')`, ws); err != nil {
		t.Fatal(err)
	}
	plan, err := store.CreatePlan(ctx, ws, juno.ID, "Lisbon for three", 3)
	if err != nil {
		t.Fatal(err)
	}
	var refs []string
	for _, q := range []partners.ServiceQuery{
		{Kind: "stays", Where: "Lisbon", FromDate: "2026-12-18", ToDate: "2026-12-20", People: 3},
		{Kind: "events", FromDate: "2026-12-19", People: 3},
	} {
		res, err := store.SearchService(ctx, ws, juno.ID, "sandbox", q)
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, res.Options[0].Ref)
		if _, _, err := store.AddPlanOption(ctx, ws, juno.ID, plan.ID, "sandbox", res.Options[0].Ref, economy.PlanItemChosen); err != nil {
			t.Fatal(err)
		}
	}

	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-ada", Scopes: []string{auth.ScopeKeys}}
	junoKey := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-b694-juno"}
	other := &auth.AuthContext{WorkspaceID: "ws-b694-other", AuthMethod: auth.MethodJWT, UserID: "user-eve", Scopes: []string{auth.ScopeKeys}}
	call := func(who *auth.AuthContext, method, path, body string) (int, string, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if who != nil {
			req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, w.Body.String(), out
	}
	shares := "/v1/workspaces/" + ws + "/plans/" + plan.ID + "/shares"

	// Only the owner shares: Juno's own key is 403, another workspace's owner 404.
	if code, _, out := call(junoKey, http.MethodPost, shares, `{"prices":true,"who":true}`); code != http.StatusForbidden {
		t.Fatalf("Juno's key sharing = %d %v, want 403", code, out)
	}
	if code, _, out := call(other, http.MethodPost, "/v1/workspaces/ws-b694-other/plans/"+plan.ID+"/shares", `{}`); code != http.StatusNotFound {
		t.Fatalf("another workspace sharing = %d %v, want 404", code, out)
	}

	// Shared with nothing chosen: a 32-character token, and the page shows the title, the days and the items only.
	code, _, link := call(owner, http.MethodPost, shares, `{"prices":false,"who":false}`)
	token, _ := link["token"].(string)
	if code != http.StatusCreated || !regexp.MustCompile(`^[A-Za-z0-9_-]{32}$`).MatchString(token) {
		t.Fatalf("sharing = %d %v, want 201 and a 32-character token", code, link)
	}
	page := "/v1/public/plan-shares/" + token
	code, raw, got := call(nil, http.MethodGet, page, "")
	days, _ := json.Marshal(got["days"])
	if code != http.StatusOK || got["title"] != "Lisbon for three" || string(days) != `["2026-12-18","2026-12-19"]` || len(got["items"].([]any)) != 2 {
		t.Fatalf("the page with nothing chosen = %d %s", code, raw)
	}
	for _, never := range append([]string{`"price"`, `"totals"`, `"shared_by"`, "Ada", "41900"}, neverOnAPlanPage(ws, juno.ID, plan.ID, refs)...) {
		if strings.Contains(raw, never) {
			t.Fatalf("the page with nothing chosen shows %q: %s", never, raw)
		}
	}
	onlyPlanPageFields(t, got)
	// B69.47: a shared plan that is not booked yet says so, and nothing more about where it stands.
	if got["status"] != "not_booked" {
		t.Fatalf("a shared, unbooked plan's page status = %v, want not_booked: %s", got["status"], raw)
	}

	// Prices and Who is going switched on: the same link, now with each price, the total, each person's share and the
	// sharer's own chosen name; still no reference, workspace, agent, payment or id.
	code, _, again := call(owner, http.MethodPost, shares, `{"prices":true,"who":true}`)
	if code != http.StatusOK || again["token"] != token {
		t.Fatalf("changing what it shows = %d %v, want 200 and the same token", code, again)
	}
	code, raw, got = call(nil, http.MethodGet, page, "")
	totals, _ := json.Marshal(got["totals"])
	if code != http.StatusOK || got["shared_by"] != "Ada" || len(totals) < 3 || !strings.Contains(raw, `"price":{`) {
		t.Fatalf("the page with prices and who = %d %s", code, raw)
	}
	for _, never := range neverOnAPlanPage(ws, juno.ID, plan.ID, refs) {
		if strings.Contains(raw, never) {
			t.Fatalf("the page with prices and who shows %q: %s", never, raw)
		}
	}
	onlyPlanPageFields(t, got)
	// B69.47: a cancelled plan's page says it is cancelled.
	if _, err := pool.Exec(ctx, `UPDATE plans SET status = 'cancelled' WHERE id = $1`, plan.ID); err != nil {
		t.Fatal(err)
	}
	if code, raw, got := call(nil, http.MethodGet, page, ""); code != http.StatusOK || got["status"] != "cancelled" {
		t.Fatalf("a cancelled plan's page = %d %s, want status cancelled", code, raw)
	}
	if _, err := pool.Exec(ctx, `UPDATE plans SET status = 'shared' WHERE id = $1`, plan.ID); err != nil {
		t.Fatal(err)
	}

	// The owner reads the link; switched off, the page answers 404 with nothing else, and so does any other token.
	if code, _, out := call(owner, http.MethodGet, shares, ""); code != http.StatusOK || out["share"].(map[string]any)["token"] != token {
		t.Fatalf("the owner reading the link = %d %v", code, out)
	}
	if code, _, out := call(owner, http.MethodDelete, shares, ""); code != http.StatusNoContent {
		t.Fatalf("switching the link off = %d %v, want 204", code, out)
	}
	if code, raw, _ := call(nil, http.MethodGet, page, ""); code != http.StatusNotFound || strings.Contains(raw, "Lisbon") {
		t.Fatalf("the page once off = %d %s, want 404 with nothing of the plan", code, raw)
	}
	if code, _, _ := call(nil, http.MethodGet, "/v1/public/plan-shares/"+strings.Repeat("A", 32), ""); code != http.StatusNotFound {
		t.Fatalf("a made-up token = %d, want 404", code)
	}
	if code, _, out := call(owner, http.MethodGet, shares, ""); code != http.StatusOK || out["share"] != nil {
		t.Fatalf("the owner reading the link once off = %d %v, want null", code, out)
	}
	// Shared again, it is a new link: the old one stays dead.
	if code, _, out := call(owner, http.MethodPost, shares, `{}`); code != http.StatusCreated || out["token"] == token {
		t.Fatalf("sharing again = %d %v, want 201 and a new token", code, out)
	}
	if code, _, _ := call(nil, http.MethodGet, page, ""); code != http.StatusNotFound {
		t.Fatalf("the old link after sharing again = %d, want 404", code)
	}
}

// neverOnAPlanPage is what a plan's public page never carries: the services' references (what a booking code is kept
// beside), the workspace, the agent, the plan's id, the owner's user id and anything about paying.
func neverOnAPlanPage(ws, agentID, planID string, refs []string) []string {
	return append([]string{ws, agentID, planID, "user-ada", "pay", "booking", `"ref"`, `"id"`, "agent", "workspace", "balance"}, refs...)
}

// onlyPlanPageFields fails unless every key of the page is one PublicPlan allows.
func onlyPlanPageFields(t *testing.T, page map[string]any) {
	t.Helper()
	allowed := map[string]bool{"status": true, "title": true, "days": true, "items": true, "totals": true, "shared_by": true, "shared_at": true, "updated_at": true}
	item := map[string]bool{"day": true, "kind": true, "title": true, "picture_url": true, "chosen": true, "price": true}
	for k := range page {
		if !allowed[k] {
			t.Fatalf("the page carries %q", k)
		}
	}
	for _, it := range page["items"].([]any) {
		for k := range it.(map[string]any) {
			if !item[k] {
				t.Fatalf("an item on the page carries %q", k)
			}
		}
	}
}
