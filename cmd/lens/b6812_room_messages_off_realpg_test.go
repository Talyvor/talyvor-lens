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
	"github.com/talyvor/lens/internal/market"
	"github.com/talyvor/lens/internal/rooms"
	"github.com/talyvor/lens/internal/tenant"
)

// B68.12 — Room messages stay off until encrypted groups: with LENS_ROOM_MESSAGES unset, posting, editing or deleting
// a room message is 403 ROOM_MESSAGES_LATER and reading them is an empty page with no events; the message stored
// before stays as it was, and the room's tasks and wallet are unchanged.
func TestB6812_RoomMessagesStayOffUntilEncryptedGroups(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const owner, member = "ws-b6812-owner", "ws-b6812-member"
	for _, ws := range []string{owner, member} {
		if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix, synthetic, company) VALUES ($1, $1, $1, true, true)`, ws); err != nil {
			t.Fatal(err)
		}
	}
	store := rooms.NewStore(pool, 3000) // as Lens runs it: LENS_ROOM_MESSAGES unset
	store.SetMarket(market.NewStore(pool))
	store.SetKeys(tenant.NewStore(pool))
	r := chi.NewRouter()
	mountRoomRoutes(r, store)
	mountRoomOwnershipRoutes(r, store)
	do := func(want int, v any, ws, method, path, body string) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(),
			&auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-" + ws, Scopes: []string{auth.ScopeKeys}}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != want || (v != nil && json.Unmarshal(w.Body.Bytes(), v) != nil) {
			t.Fatalf("%s %s as %s = %d %s, want %d", method, path, ws, w.Code, w.Body.String(), want)
		}
		return w.Body.String()
	}
	var room rooms.Detail
	do(http.StatusCreated, &room, owner, http.MethodPost, "/v1/workspaces/"+owner+"/rooms",
		`{"title":"Launch copy","terms":{"spend_policy":"members_with_spend"}}`)
	if room.Wallet == nil {
		t.Fatalf("created room = %+v, want its wallet", room)
	}
	base := "/v1/rooms/" + room.ID
	do(http.StatusCreated, nil, member, http.MethodPost, base+"/join", `{"terms_version":1}`)
	do(http.StatusOK, nil, owner, http.MethodPut, base+"/rate-card", `{"pool_points":10000,"sizes":[{"size":"S","hours":2,"points_per_hour":50}]}`)
	var task rooms.Task
	do(http.StatusCreated, &task, owner, http.MethodPost, base+"/tasks", `{"title":"Write the onboarding copy","size":"S"}`)

	// A message posted while messages were on, as Phase 3 turns them back on.
	before := rooms.NewStore(pool, 3000)
	before.SetMessages(true)
	stored, err := before.Post(ctx, member, "user-"+member, room.ID, "posted before messages went off")
	if err != nil {
		t.Fatal(err)
	}

	const later = `{"code":"ROOM_MESSAGES_LATER","error":"Messages in Rooms come with encrypted groups."}`
	for _, c := range []struct{ ws, method, path, body string }{
		{member, http.MethodPost, base + "/messages", `{"body":"hello"}`},
		{member, http.MethodPatch, base + "/messages/" + stored.ID, `{"body":"edited"}`},
		{owner, http.MethodDelete, base + "/messages/" + stored.ID, ""},
	} {
		if got := strings.TrimSpace(do(http.StatusForbidden, nil, c.ws, c.method, c.path, c.body)); got != later {
			t.Fatalf("%s %s = %s, want %s", c.method, c.path, got, later)
		}
	}

	var page rooms.Page
	if body := do(http.StatusOK, &page, member, http.MethodGet, base+"/messages", ""); len(page.Messages) != 0 || page.More ||
		!strings.Contains(body, `"messages":[]`) {
		t.Fatalf("GET messages = %s, want an empty list", body)
	}
	if events, err := store.Events(ctx, member, room.ID, 0); err != nil || len(events) != 0 {
		t.Fatalf("events = %+v, %v; want none", events, err)
	}

	// Nothing stored is touched: the one message stands as posted, and no other was written.
	var body string
	var texts int
	if err := pool.QueryRow(ctx, `SELECT (SELECT body FROM room_messages WHERE id = $1 AND deleted_at IS NULL AND edited_at IS NULL),
		(SELECT count(*) FROM room_messages WHERE room_id = $2 AND kind = 'text')`, stored.ID, room.ID).Scan(&body, &texts); err != nil {
		t.Fatal(err)
	}
	if body != "posted before messages went off" || texts != 1 {
		t.Fatalf("stored = %q with %d text messages, want the one message untouched", body, texts)
	}

	// The room's tasks and wallet are as they were.
	var board []rooms.Task
	do(http.StatusOK, &board, member, http.MethodGet, base+"/tasks", "")
	if len(board) != 1 || board[0].ID != task.ID {
		t.Fatalf("tasks = %+v, want %s", board, task.ID)
	}
	var now rooms.Detail
	do(http.StatusOK, &now, owner, http.MethodGet, base, "")
	if now.Wallet == nil || now.Wallet.AgentID != room.Wallet.AgentID {
		t.Fatalf("wallet now = %+v, want %+v", now.Wallet, room.Wallet)
	}
}
