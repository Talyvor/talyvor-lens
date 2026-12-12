package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
)

// B69.5 — an agent reads what its owner attached only through get_message_attachment, on its own thread:
// read_owner_messages names each attachment (a link without its text), the tool answers a photo as an MCP image block
// of the kept bytes and a link as its text, and another agent's key — of the same workspace, or of another — is refused
// the attachment even by its id, as is an upload not yet sent.
func TestB695_AnAgentReadsItsOwnersAttachmentsOnlyInItsOwnThread(t *testing.T) {
	pool := savingsTestPool(t)
	ctx := context.Background()
	const ws, other = "ws-b695-mcp", "ws-b695-other"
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
	for _, k := range []struct{ ws, agent, key string }{{ws, juno.ID, "key-b695-juno"}, {ws, pixel.ID, "key-b695-pixel"}, {other, stranger.ID, "key-b695-stranger"}} {
		if err := store.AttachAgentKey(ctx, k.ws, k.agent, k.key); err != nil {
			t.Fatal(err)
		}
	}
	var enc bytes.Buffer
	if err := png.Encode(&enc, image.NewGray(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	photo, err := store.UploadThreadAttachment(ctx, ws, juno.ID, "owner", enc.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	waiting, err := store.UploadThreadAttachment(ctx, ws, juno.ID, "owner", enc.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	m, err := store.PostOwnerMessage(ctx, ws, juno.ID, "owner", "This one, by the sea.", []string{photo.ID}, []string{"https://stay.example/42"})
	if err != nil || len(m.Attachments) != 2 {
		t.Fatalf("the owner's message = %v %v", m, err)
	}
	link := m.Attachments[1].ID

	srv := newServer(pool, nil, nil, nil, nil, "test")
	srv.SetAgentBank(store)
	srv.SetThreads(store)
	type block struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		MimeType string `json:"mimeType"`
		Data     string `json:"data"`
	}
	call := func(workspaceID, key, tool, args string) ([]block, bool) {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{APIKeyID: key, WorkspaceID: workspaceID}))
		w := httptest.NewRecorder()
		srv.HandleRPC(w, req)
		var out struct {
			Result struct {
				Content []block `json:"content"`
				IsError bool    `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Result.Content) == 0 {
			t.Fatalf("%s: %s", tool, w.Body.String())
		}
		return out.Result.Content, out.Result.IsError
	}

	// read_owner_messages names both attachments, the link without its text.
	got, refused := call(ws, "key-b695-juno", "read_owner_messages", `{}`)
	var page economy.ThreadSincePage
	if err := json.Unmarshal([]byte(got[0].Text), &page); refused || err != nil || len(page.Messages) != 1 || len(page.Messages[0].Attachments) != 2 ||
		page.Messages[0].Attachments[0].Kind != "photo" || page.Messages[0].Attachments[1].URL != "" {
		t.Fatalf("read_owner_messages = %v %v, want the message and its 2 attachments, the link's text left out", got, refused)
	}

	// The photo, as an image block of exactly the kept bytes; the link as its text.
	got, refused = call(ws, "key-b695-juno", "get_message_attachment", `{"attachment":"`+photo.ID+`"}`)
	_, kept, err := store.ThreadAttachment(ctx, ws, juno.ID, photo.ID)
	if err != nil {
		t.Fatal(err)
	}
	if refused || len(got) != 2 || got[1].Type != "image" || got[1].MimeType != "image/png" || got[1].Data != base64.StdEncoding.EncodeToString(kept) {
		t.Fatalf("Juno reads its photo = %v %v, want an image block of the kept PNG", got, refused)
	}
	if got, refused = call(ws, "key-b695-juno", "get_message_attachment", `{"attachment":"`+link+`"}`); refused || !strings.Contains(got[0].Text, `"url":"https://stay.example/42"`) {
		t.Fatalf("Juno reads its link = %v %v", got, refused)
	}

	// Another agent's key, of this workspace or another, and an upload not yet sent: refused, nothing of it answered.
	for _, c := range []struct{ name, ws, key, id string }{
		{"Pixel, of the same workspace", ws, "key-b695-pixel", photo.ID},
		{"an agent of another workspace", other, "key-b695-stranger", photo.ID},
		{"an upload not yet sent", ws, "key-b695-juno", waiting.ID},
	} {
		got, refused := call(c.ws, c.key, "get_message_attachment", `{"attachment":"`+c.id+`"}`)
		if !refused || len(got) != 1 || strings.Contains(got[0].Text, "image/png") {
			t.Fatalf("%s reads attachment %s = %v %v, want refused", c.name, c.id, got, refused)
		}
	}
	var logged int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_tool_calls WHERE tool = 'get_message_attachment'`).Scan(&logged); err != nil || logged != 5 {
		t.Fatalf("agent_tool_calls logged %d get_message_attachment calls (%v), want 5", logged, err)
	}
}
