package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/partners"
)

// B69.2 — search through open doors. Mounted behind workspaceIsolationMiddleware as main.go mounts it. The owner
// searches the Sandbox test service and gets its sample options as data; an agent's key searches only a service it was
// given the search ability at (403 before, 200 after); a service whose door's key is not set answers "Not yet".
func TestB692_SearchThroughOpenDoors(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b692"
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetServiceDoors(partners.NewServiceDoors("", ""))
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(workspaceIsolationMiddleware)
		mountAgentServiceRoutes(authed, store)
	})
	juno, err := store.CreateAgent(ctx, ws, "Juno", "user-ada")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, ws, juno.ID, "key-b692-juno"); err != nil {
		t.Fatal(err)
	}
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-ada", Scopes: []string{auth.ScopeKeys}}
	junoKey := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-b692-juno"}
	search := func(who *auth.AuthContext, service, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/workspaces/"+ws+"/services/"+service+"/search", strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	const stays = `{"kind":"stays","where":"Lisbon","from_date":"2026-12-18","to_date":"2026-12-20"}`

	// The owner searches the Sandbox test service: its sample stays, each a test, as data.
	code, out := search(owner, "sandbox", stays)
	if code != http.StatusOK || out["note"] != economy.ServiceOutsideNote {
		t.Fatalf("the owner's search = %d %v", code, out)
	}
	opts := out["options"].([]any)
	if len(opts) != 2 {
		t.Fatalf("the owner's search = %d options, want the 2 sample stays", len(opts))
	}
	first := opts[0].(map[string]any)
	if first["test"] != true || first["ref"] != "test_stay-harbour_20261218" || first["price"].(map[string]any)["amount_minor"] != float64(28400) {
		t.Fatalf("the first stay = %v, want the Harbour Rooms test stay at 28400 for two nights", first)
	}

	// A workspace key that is no agent's, and a role, search as nobody.
	for _, who := range []*auth.AuthContext{
		{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-b692-not-an-agent"},
		{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-bo", Role: "viewer", Scopes: []string{auth.ScopeKeys}},
	} {
		if code, out := search(who, "sandbox", stays); code != http.StatusForbidden {
			t.Fatalf("%s searching as the owner = %d %v, want 403", who.AuthMethod, code, out)
		}
	}

	// Juno's key, never given the service, is refused.
	if code, out := search(junoKey, "sandbox", stays); code != http.StatusForbidden {
		t.Fatalf("Juno's search, not given the service = %d %v, want 403", code, out)
	}
	if _, err := store.GrantAgentService(ctx, ws, juno.ID, "sandbox", economy.ServiceGrant{Abilities: []string{"search"}, LimitMinor: 50000, Currency: "GBP"}, nil); err != nil {
		t.Fatal(err)
	}
	if code, out := search(junoKey, "sandbox", stays); code != http.StatusOK || len(out["options"].([]any)) != 2 {
		t.Fatalf("Juno's search, given search there = %d %v, want 200 and the 2 stays", code, out)
	}

	// A service whose door's key is not set: "Not yet", for the owner and the agent alike.
	for _, who := range []*auth.AuthContext{owner, junoKey} {
		if code, out := search(who, "duffel", `{"origin":"LHR","where":"LIS","from_date":"2026-12-18"}`); code != http.StatusConflict ||
			!strings.HasPrefix(out["error"].(string), "Not yet") {
			t.Fatalf("searching Duffel without its key = %d %v, want 409 Not yet", code, out)
		}
	}
	if code, out := search(owner, "sandbox", `{"from_date":"18/12/2026"}`); code != http.StatusBadRequest {
		t.Fatalf("a date not YYYY-MM-DD = %d %v, want 400", code, out)
	}
}
