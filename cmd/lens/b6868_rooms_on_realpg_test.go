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

	"github.com/talyvor/lens/internal/areas"
	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/market"
	"github.com/talyvor/lens/internal/operatoraudit"
	"github.com/talyvor/lens/internal/rooms"
	"github.com/talyvor/lens/internal/tenant"
)

// B68.68 — Rooms are on for every workspace (Talyvor Chat brings them back, Nick 29 Nov): a workspace the operator
// never switched anything on for lists rooms and creates a Room through the area gate; Room messages stay off as
// B68.12 left them; every other area stays off until the operator switches it on.
func TestB6868_RoomsAreOnForEveryWorkspace(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b6868-default"
	if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix, synthetic, company) VALUES ($1, $1, $1, true, true)`, ws); err != nil {
		t.Fatal(err)
	}
	roomStore := rooms.NewStore(pool, 3000) // as Lens runs it: LENS_ROOM_MESSAGES unset
	roomStore.SetMarket(market.NewStore(pool))
	roomStore.SetKeys(tenant.NewStore(pool))
	areaStore := areas.NewStore(pool)

	reached := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				next.ServeHTTP(w, req.WithContext(auth.WithAuthContext(req.Context(),
					&auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-" + ws, Scopes: []string{auth.ScopeKeys}})))
			})
		})
		authed.Use(workspaceIsolationMiddleware)
		authed.Use(areaGate(areaStore))
		mountRoomRoutes(authed, roomStore)
		mountRoomOwnershipRoutes(authed, roomStore)
		mountAreaRoutes(authed, areaStore)
		authed.Get("/v1/marketplace/listings", reached)
	})
	do := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w
	}

	if w := do(http.MethodGet, "/v1/workspaces/"+ws+"/areas", ""); w.Code != http.StatusOK || w.Body.String() != `{"areas":["rooms"]}`+"\n" {
		t.Fatalf("areas of a workspace never switched on = %d %q; want rooms listed", w.Code, w.Body)
	}

	w := do(http.MethodPost, "/v1/workspaces/"+ws+"/rooms", `{"title":"Launch copy","terms":{"spend_policy":"members_with_spend"}}`)
	var room rooms.Detail
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &room) != nil || room.ID == "" {
		t.Fatalf("creating a Room = %d %s; want 201", w.Code, w.Body)
	}
	if w := do(http.MethodGet, "/v1/rooms/"+room.ID, ""); w.Code != http.StatusOK {
		t.Fatalf("opening the Room = %d %s; want 200", w.Code, w.Body)
	}

	const later = `{"code":"ROOM_MESSAGES_LATER","error":"Messages in Rooms come with encrypted groups."}`
	if w := do(http.MethodPost, "/v1/rooms/"+room.ID+"/messages", `{"body":"hello"}`); w.Code != http.StatusForbidden ||
		strings.TrimSpace(w.Body.String()) != later {
		t.Fatalf("a room message post = %d %s; want 403 %s", w.Code, w.Body, later)
	}

	if w := do(http.MethodGet, "/v1/marketplace/listings", ""); w.Code != http.StatusNotFound {
		t.Fatalf("the marketplace = %d; want 404, still off", w.Code)
	}

	// The operator cannot switch Rooms off for one workspace: the switch would say off while the gate passes.
	if err := areaStore.Switch(ctx, ws, areas.Rooms, false, "operator@talyvor.com"); !errors.Is(err, operatoraudit.ErrInvalid) {
		t.Fatalf("switching Rooms off = %v; want refused", err)
	}
}
