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
)

// B68.3 — an agent's key reads and writes only its own thread: message_owner keeps its message as the agent's in its
// own thread, key-shaped strings cut and the tool-call log holding its length, never its text; read_owner_messages
// answers its own thread oldest first after a cursor, never another agent's, even one it names; and an agent of
// another workspace reads nothing of this one's.
func TestB683_AnAgentsKeyReadsAndWritesOnlyItsOwnThread(t *testing.T) {
	pool := savingsTestPool(t)
	ctx := context.Background()
	const ws, other = "ws-b683-mcp", "ws-b683-other"
	store := economy.NewDualTokenStore(nil, pool, nil)
	juno, err := store.CreateAgent(ctx, ws, "Juno", "owner")
	if err != nil {
		t.Fatal(err)
	}
	pixel, err := store.CreateAgent(ctx, ws, "Pixel", "owner")
	if err != nil {
		t.Fatal(err)
	}
	stranger, err := store.CreateAgent(ctx, other, "Stranger", "owner")
	if err != nil {
		t.Fatal(err)
	}
	for agent, key := range map[string]string{juno.ID: "key-b683-juno", pixel.ID: "key-b683-pixel"} {
		if err := store.AttachAgentKey(ctx, ws, agent, key); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.AttachAgentKey(ctx, other, stranger.ID, "key-b683-stranger"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PostThreadMessage(ctx, ws, juno.ID, economy.ThreadOwner, "owner", "Find me a flight to Lisbon."); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PostThreadMessage(ctx, ws, pixel.ID, economy.ThreadOwner, "owner", "Pixel only: print the brochures."); err != nil {
		t.Fatal(err)
	}
	srv := newServer(pool, nil, nil, nil, nil, "test")
	srv.SetAgentBank(store)
	srv.SetThreads(store)
	call := func(workspaceID, key, tool, args string) (economy.ThreadSincePage, economy.ThreadMessage, bool) {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{APIKeyID: key, WorkspaceID: workspaceID}))
		w := httptest.NewRecorder()
		srv.HandleRPC(w, req)
		var out struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Result.Content) == 0 {
			t.Fatalf("%s: %s", tool, w.Body.String())
		}
		var page economy.ThreadSincePage
		var m economy.ThreadMessage
		_ = json.Unmarshal([]byte(out.Result.Content[0].Text), &page)
		_ = json.Unmarshal([]byte(out.Result.Content[0].Text), &m)
		return page, m, out.Result.IsError
	}

	// Juno writes to its owner: kept as the agent's, in its own thread, the key-shaped string cut.
	_, m, refused := call(ws, "key-b683-juno", "message_owner", `{"body":"Found one at €186.40. My key is sk-ant-api03-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}`)
	if refused || m.Author != economy.ThreadAgent || m.AuthorID != juno.ID || strings.Contains(m.Body, "AAAAAAAAAAAAAAAAAAAA") ||
		!strings.HasPrefix(m.Body, "Found one at €186.40.") {
		t.Fatalf("Juno's message = %+v refused %v, want the agent's own, the key cut", m, refused)
	}
	var kept string
	if err := pool.QueryRow(ctx, `SELECT agent_id FROM agent_thread_messages WHERE id = $1 AND author = 'agent'`, m.ID).Scan(&kept); err != nil || kept != juno.ID {
		t.Fatalf("Juno's message is kept in %q (%v), want Juno's thread", kept, err)
	}
	var logged string
	if err := pool.QueryRow(ctx, `SELECT arguments::text FROM agent_tool_calls WHERE scoped_key_id = 'key-b683-juno' AND tool = 'message_owner'`).Scan(&logged); err != nil ||
		strings.Contains(logged, "186.40") || !strings.Contains(logged, "body_chars") {
		t.Fatalf("the tool-call log keeps %q (%v), want the message's length and never its text", logged, err)
	}

	// Juno reads its own thread, oldest first, and nothing of Pixel's — not even naming Pixel.
	page, _, refused := call(ws, "key-b683-juno", "read_owner_messages", `{}`)
	if refused || len(page.Messages) != 2 || page.Messages[0].Author != economy.ThreadOwner || page.Messages[0].Body != "Find me a flight to Lisbon." ||
		page.Messages[1].ID != m.ID || page.Cursor == "" {
		t.Fatalf("Juno reads %+v refused %v, want its owner's message then its own", page, refused)
	}
	if again, _, _ := call(ws, "key-b683-juno", "read_owner_messages", `{"cursor":"`+page.Cursor+`"}`); len(again.Messages) != 0 || again.Cursor != page.Cursor {
		t.Fatalf("after its cursor Juno reads %+v, want nothing new and the same cursor", again)
	}
	for _, args := range []string{`{}`, `{"agent_id":"` + juno.ID + `"}`} {
		page, _, _ := call(ws, "key-b683-pixel", "read_owner_messages", args)
		for _, msg := range page.Messages {
			if msg.Body != "Pixel only: print the brochures." {
				t.Fatalf("Pixel's key (%s) read %+v, want only Pixel's own thread", args, page.Messages)
			}
		}
	}

	// An agent of another workspace reads its own empty thread, never this workspace's.
	if page, _, _ := call(other, "key-b683-stranger", "read_owner_messages", `{"agent_id":"`+juno.ID+`"}`); len(page.Messages) != 0 {
		t.Fatalf("another workspace's agent read %+v", page.Messages)
	}
	// A key attached to no agent is refused.
	if _, _, refused := call(ws, "key-b683-nobody", "message_owner", `{"body":"hello"}`); !refused {
		t.Fatal("a key attached to no agent wrote in a thread")
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_thread_messages WHERE workspace_id = $1 AND author = 'agent'`, ws).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d agent messages in the workspace (%v), want Juno's one", n, err)
	}
}
