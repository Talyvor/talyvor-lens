package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/tenant"
	"github.com/talyvor/lens/internal/workspace"
)

// B68.2 — a thread per agent, kept on the server: the owner writes to an agent and reads it back, through the real
// auth middleware; the owner of another workspace gets 404 for the agent, a role session of another workspace 403, a
// Viewer may read but not write, and an agent's own key gets 403 on these owner routes. Pages go newest first by
// cursor, a key-shaped string is cut before it is kept, and the 61st message in a minute is refused, each asserted on
// agent_thread_messages.
func TestAgentThread_TheOwnerWritesAndReadsAndNobodyElseDoes(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, other, secret = "ws-thread", "ws-thread-other", "b682-provision-secret"
	wsm := workspace.New(pool)
	for _, id := range []string{ws, other} {
		if err := wsm.RegisterWorkspace(ctx, workspace.Workspace{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	store := economy.NewDualTokenStore(nil, pool, nil)
	am := auth.NewManager("", key, auth.New(pool), tenant.NewStore(pool)).WithRoles(wsm)
	var turns []string // B68.3: the owner's messages that started a reply turn
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(auth.AuthMiddleware(auth.New(pool), am))
		authed.Use(workspaceIsolationMiddleware)
		mountAgentAccountRoutes(authed, store, tenant.NewStore(pool))
		mountAgentThreadRoutes(authed, store, func(wsID, agentID, messageID string) { turns = append(turns, wsID+"/"+agentID+"/"+messageID) })
		mountWorkspaceRoleRoutes(authed, wsm)
	})
	mountRoleSessionRoute(r, secret, wsm, func(workspaceID, personKey, role string, ttl time.Duration) (string, error) {
		return auth.GenerateRoleToken(workspaceID, personKey, role, key, ttl)
	})
	call := func(token, method, path, body string, hdr ...string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	rows := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_thread_messages`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	owner, err := auth.GenerateToken(ws, ws, provisionScopes, key, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	otherOwner, err := auth.GenerateToken(other, other, provisionScopes, key, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	a, err := store.CreateAgent(ctx, ws, "buyer", "owner")
	if err != nil {
		t.Fatal(err)
	}
	thread := "/v1/workspaces/" + ws + "/agents/" + a.ID

	// The owner writes, and reads it back with no read marker until it marks the thread read.
	code, m := call(owner, http.MethodPost, thread+"/messages", `{"body":"  Book the Lisbon print run.\nUnder £500.  "}`)
	if code != http.StatusCreated || m["author"] != "owner" || m["body"] != "Book the Lisbon print run.\nUnder £500." {
		t.Fatalf("the owner writes = %d %v", code, m)
	}
	if want := ws + "/" + a.ID + "/" + m["id"].(string); len(turns) != 1 || turns[0] != want {
		t.Fatalf("the owner's message started turns %v, want one for %s", turns, want)
	}
	code, page := call(owner, http.MethodGet, thread+"/messages", ``)
	if msgs, _ := page["messages"].([]any); code != http.StatusOK || len(msgs) != 1 || page["read_at"] != nil {
		t.Fatalf("the owner reads = %d %v, want its one message and no read marker", code, page)
	}
	if code, out := call(owner, http.MethodPost, thread+"/read", ``); code != http.StatusOK || out["read_at"] == nil {
		t.Fatalf("the owner marks it read = %d %v", code, out)
	}
	if _, page := call(owner, http.MethodGet, thread+"/messages", ``); page["read_at"] == nil {
		t.Fatalf("the read marker is not read back: %v", page)
	}
	var author, authorID string
	if err := pool.QueryRow(ctx, `SELECT author, author_id FROM agent_thread_messages WHERE workspace_id = $1 AND agent_id = $2`,
		ws, a.ID).Scan(&author, &authorID); err != nil || author != "owner" || authorID != ws {
		t.Fatalf("the kept row = %q %q %v, want owner by the owner's user id", author, authorID, err)
	}

	// Another workspace's owner: the agent is not one of its own (404), and the agent's own workspace is not its (403).
	for _, path := range []string{"/v1/workspaces/" + other + "/agents/" + a.ID + "/messages"} {
		if code, _ := call(otherOwner, http.MethodGet, path, ``); code != http.StatusNotFound {
			t.Fatalf("another workspace's owner reads = %d, want 404", code)
		}
		if code, _ := call(otherOwner, http.MethodPost, path, `{"body":"hello"}`); code != http.StatusNotFound {
			t.Fatalf("another workspace's owner writes = %d, want 404", code)
		}
	}
	if code, _ := call(otherOwner, http.MethodGet, thread+"/messages", ``); code != http.StatusForbidden {
		t.Fatalf("another workspace's owner names this workspace = %d, want 403", code)
	}

	// Role sessions: a Viewer reads and marks read but never writes; a role in another workspace reaches nothing here.
	session := func(account, identity, email, role string, as string) string {
		t.Helper()
		if code, out := call(as, http.MethodPut, "/v1/workspaces/"+account+"/roles", `{"email":"`+email+`","role":"`+role+`"}`); code != http.StatusOK {
			t.Fatalf("give %s %s = %d %v", email, role, code, out)
		}
		_, out := call("", http.MethodPost, "/v1/provision/roles",
			`{"identity":"`+identity+`","email":"`+email+`","mode":"session","account_id":"`+account+`"}`, provisionSecretHeader, secret)
		tok, _ := out["token"].(string)
		if tok == "" {
			t.Fatalf("no session for %s: %v", email, out)
		}
		return tok
	}
	viewer := session(ws, "iss|vera", "vera@thread.test", "viewer", owner)
	finance := session(ws, "iss|fin", "fin@thread.test", "finance", owner)
	outsider := session(other, "iss|out", "out@thread.test", "admin", otherOwner)
	if code, _ := call(viewer, http.MethodGet, thread+"/messages", ``); code != http.StatusOK {
		t.Fatalf("the viewer reads = %d, want 200", code)
	}
	if code, _ := call(viewer, http.MethodPost, thread+"/read", ``); code != http.StatusOK {
		t.Fatalf("the viewer marks it read = %d, want 200", code)
	}
	if code, _ := call(viewer, http.MethodPost, thread+"/messages", `{"body":"from the viewer"}`); code != http.StatusForbidden || len(turns) != 1 {
		t.Fatalf("the viewer writes = %d and %d turns started, want 403 and none", code, len(turns))
	}
	for _, path := range []string{thread + "/messages", thread + "/read"} {
		if code, _ := call(outsider, http.MethodPost, path, `{"body":"from outside"}`); code != http.StatusForbidden {
			t.Fatalf("another workspace's admin POST %s = %d, want 403", path, code)
		}
	}
	if code, _ := call(outsider, http.MethodGet, thread+"/messages", ``); code != http.StatusForbidden {
		t.Fatalf("another workspace's admin reads = %d, want 403", code)
	}
	// Finance writes, kept under its own person, never the owner's.
	if code, out := call(finance, http.MethodPost, thread+"/messages", `{"body":"Finance here"}`); code != http.StatusCreated || out["author_id"] == "" || out["author_id"] == ws {
		t.Fatalf("finance writes = %d %v", code, out)
	}
	if n := rows(); n != 2 {
		t.Fatalf("agent_thread_messages holds %d rows, want the owner's and finance's 2", n)
	}

	// An agent's own key: 403 on every owner route of its own thread.
	code, k := call(owner, http.MethodPost, thread+"/keys", `{"name":"buyer's key"}`)
	agentToken, _ := k["key"].(string)
	if code != http.StatusCreated || agentToken == "" {
		t.Fatalf("issue the agent's key = %d %v", code, k)
	}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, thread + "/messages", ``},
		{http.MethodPost, thread + "/messages", `{"body":"I am the owner"}`},
		{http.MethodPost, thread + "/read", ``},
	} {
		if code, _ := call(agentToken, c.method, c.path, c.body); code != http.StatusForbidden {
			t.Fatalf("the agent's key %s %s = %d, want 403", c.method, c.path, code)
		}
	}
	if n := rows(); n != 2 {
		t.Fatalf("agent_thread_messages holds %d rows after the refused writes, want 2", n)
	}

	// A key-shaped string is cut before it is kept; an empty message and one over 4,000 characters are refused.
	leak := "use sk-ant-api03-" + strings.Repeat("Q", 40) + " for it"
	if code, out := call(owner, http.MethodPost, thread+"/messages", `{"body":"`+leak+`"}`); code != http.StatusCreated || strings.Contains(out["body"].(string), "QQQQ") {
		t.Fatalf("a key in the message = %d %v, want it cut", code, out)
	}
	var kept int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_thread_messages WHERE body LIKE '%QQQQ%'`).Scan(&kept); err != nil || kept != 0 {
		t.Fatalf("%d kept rows carry the key (%v), want 0", kept, err)
	}
	for _, body := range []string{`{"body":"   "}`, `{"body":"` + strings.Repeat("x", economy.ThreadBodyMax+1) + `"}`} {
		if code, _ := call(owner, http.MethodPost, thread+"/messages", body); code != http.StatusBadRequest {
			t.Fatalf("a message of %d bytes = %d, want 400", len(body), code)
		}
	}

	// Cursor paging, newest first, no message twice and none missed.
	for i := 4; i <= 9; i++ {
		if code, _ := call(owner, http.MethodPost, thread+"/messages", fmt.Sprintf(`{"body":"message %d"}`, i)); code != http.StatusCreated {
			t.Fatalf("message %d = %d", i, code)
		}
	}
	var seen []string
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("paging does not end")
		}
		_, page := call(owner, http.MethodGet, thread+"/messages?limit=4&cursor="+cursor, ``)
		for _, m := range page["messages"].([]any) {
			seen = append(seen, m.(map[string]any)["body"].(string))
		}
		next, _ := page["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	if len(seen) != 9 || seen[0] != "message 9" || seen[5] != "message 4" || !strings.HasPrefix(seen[8], "Book the Lisbon") {
		t.Fatalf("paged newest first = %q, want all 9 from message 9 to the first", seen)
	}
	if code, _ := call(owner, http.MethodGet, thread+"/messages?cursor=not-a-cursor", ``); code != http.StatusBadRequest {
		t.Fatalf("a made-up cursor = %d, want 400", code)
	}

	// 60 messages a minute per thread: the thread holds 9 from the last minute, so the 52nd more is refused.
	for i := 0; i < economy.ThreadPerMinute-9; i++ {
		if code, out := call(owner, http.MethodPost, thread+"/messages", `{"body":"busy"}`); code != http.StatusCreated {
			t.Fatalf("message %d of the minute = %d %v", 10+i, code, out)
		}
	}
	if code, _ := call(owner, http.MethodPost, thread+"/messages", `{"body":"one too many"}`); code != http.StatusTooManyRequests {
		t.Fatalf("the 61st message in a minute = %d, want 429", code)
	}
	if n := rows(); n != economy.ThreadPerMinute {
		t.Fatalf("agent_thread_messages holds %d rows, want %d", n, economy.ThreadPerMinute)
	}
}
