package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
)

// B69.1 — service_suggest_connect, from an agent's own key, shows its owner a service from Lens's list as a card in
// its own thread and grants nothing; a service not on the list is refused with the list.
func TestB691_AnAgentShowsAServiceToConnectAndIsGivenNothing(t *testing.T) {
	pool := savingsTestPool(t)
	ctx := context.Background()
	const ws = "ws-b691-mcp"
	store := economy.NewDualTokenStore(nil, pool, nil)
	juno, err := store.CreateAgent(ctx, ws, "Juno", "owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, ws, juno.ID, "key-b691-juno"); err != nil {
		t.Fatal(err)
	}
	srv := newServer(pool, nil, nil, nil, nil, "test")
	srv.SetAgentBank(store)
	srv.SetThreads(store)
	call := func(args string) string {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"service_suggest_connect","arguments":` + args + `}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{APIKeyID: "key-b691-juno", WorkspaceID: ws}))
		w := httptest.NewRecorder()
		srv.HandleRPC(w, req)
		return w.Body.String()
	}
	if out := call(`{"service":"tramline"}`); !strings.Contains(out, `"isError":true`) || !strings.Contains(out, "sandbox") {
		t.Fatalf("a service not on the list = %s, want a refusal naming the list", out)
	}
	if out := call(`{"service":"sandbox"}`); strings.Contains(out, `"isError":true`) || !strings.Contains(out, "Sandbox test service") {
		t.Fatalf("suggesting the Sandbox test service = %s", out)
	}
	page, err := store.ThreadTimeline(ctx, ws, juno.ID, "owner", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Kind != economy.ThreadItemService || page.Items[0].Service.Service.ID != "sandbox" {
		t.Fatalf("Juno's thread = %+v, want the one service card", page.Items)
	}
	var connected int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_services WHERE workspace_id = $1`, ws).Scan(&connected); err != nil || connected != 0 {
		t.Fatalf("%d connections after a suggestion (%v), want none", connected, err)
	}
}
