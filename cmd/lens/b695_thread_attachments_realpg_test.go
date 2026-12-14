package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/jpeg"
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

// b695Where is the GPS position and camera a test photo carries in its EXIF: it must never be kept.
const b695Where = "GPS 47.0105N 28.8638E Pixel 9"

// b695Photo is a JPEG whose EXIF holds b695Where.
func b695Photo(t *testing.T) []byte {
	t.Helper()
	var enc bytes.Buffer
	if err := jpeg.Encode(&enc, image.NewGray(image.Rect(0, 0, 16, 16)), nil); err != nil {
		t.Fatal(err)
	}
	exif := []byte("Exif\x00\x00MM\x00\x2a\x00\x00\x00\x08\x00\x01")
	exif = append(exif, 0x88, 0x25, 0, 2, 0, 0, 0, byte(len(b695Where)), 0, 0, 0, 26, 0, 0, 0, 0) // a GPS entry pointing at b695Where
	exif = append(exif, b695Where...)
	seg := binary.BigEndian.AppendUint16([]byte{0xFF, 0xE1}, uint16(len(exif)+2))
	return append(append(append([]byte{0xFF, 0xD8}, seg...), exif...), enc.Bytes()[2:]...)
}

// B69.5 — a photo, a PDF and a link in an owner's message, through the real auth middleware: the photo is kept without
// its EXIF and GPS position, a file that is not a photo or a PDF is refused by its bytes whatever it claims to be, a
// file over 10 MB is refused, the message carries at most four, an agent's own key gets 403 on these owner routes and
// another workspace's owner 404, and deleting the message deletes its attachments — each asserted on
// agent_thread_attachments.
func TestB695_APhotoAPDFAndALinkGoIntoAnAgentsChatCleaned(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, other = "ws-b695", "ws-b695-other"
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
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(auth.AuthMiddleware(auth.New(pool), am))
		authed.Use(workspaceIsolationMiddleware)
		mountAgentAccountRoutes(authed, store, tenant.NewStore(pool))
		mountAgentThreadRoutes(authed, store, nil)
	})
	call := func(token, method, path string, body []byte, contentType string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	decode := func(w *httptest.ResponseRecorder) map[string]any {
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	rows := func(where string, args ...any) (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_thread_attachments WHERE `+where, args...).Scan(&n); err != nil {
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
	a, err := store.CreateAgent(ctx, ws, "Juno", "owner")
	if err != nil {
		t.Fatal(err)
	}
	thread := "/v1/workspaces/" + ws + "/agents/" + a.ID

	// The photo: kept without its EXIF and GPS position, whatever name or type the sender gave it.
	in := b695Photo(t)
	w := call(owner, http.MethodPost, thread+"/attachments", in, "application/octet-stream")
	photo := decode(w)
	if w.Code != http.StatusCreated || photo["kind"] != "photo" || photo["type"] != "image/jpeg" {
		t.Fatalf("upload the photo = %d %v", w.Code, photo)
	}
	var kept []byte
	if err := pool.QueryRow(ctx, `SELECT data FROM agent_thread_attachments WHERE id::text = $1`, photo["id"]).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(in, []byte(b695Where)) || bytes.Contains(kept, []byte("GPS")) || bytes.Contains(kept, []byte("Exif")) ||
		bytes.Contains(kept, []byte{0x88, 0x25}) {
		t.Fatalf("the kept photo still carries its EXIF or GPS position (%d bytes)", len(kept))
	}
	if _, err := jpeg.Decode(bytes.NewReader(kept)); err != nil {
		t.Fatalf("the kept photo does not open: %v", err)
	}

	// A wrong type is refused by its bytes, even named and labelled a photo; nothing is kept.
	for name, b := range map[string][]byte{
		"a GIF":                  []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"),
		"a page that says jpeg":  []byte("<!doctype html><script>alert(1)</script>"),
		"an SVG":                 []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`),
		"a JPEG's start and not": {0xFF, 0xD8, 0xFF, 0xD9},
	} {
		if w := call(owner, http.MethodPost, thread+"/attachments?name=photo.jpg", b, "image/jpeg"); w.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("%s = %d %s, want 415", name, w.Code, w.Body.String())
		}
	}
	// The size cap: one byte over 10 MB is refused, and nothing is kept.
	big := append(append([]byte{}, in...), make([]byte, economy.ThreadAttachmentBytesMax+1-len(in))...)
	if w := call(owner, http.MethodPost, thread+"/attachments", big, ""); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("a file of 10 MB and a byte = %d, want 413", w.Code)
	}
	if n := rows(`workspace_id = $1`, ws); n != 1 {
		t.Fatalf("agent_thread_attachments holds %d rows after the refused uploads, want the photo's 1", n)
	}
	w = call(owner, http.MethodPost, thread+"/attachments", []byte("%PDF-1.7\n1 0 obj<<>>endobj\n%%EOF\n"), "")
	pdf := decode(w)
	if w.Code != http.StatusCreated || pdf["kind"] != "pdf" || pdf["type"] != "application/pdf" {
		t.Fatalf("upload the PDF = %d %v", w.Code, pdf)
	}

	// An agent's own key: 403 on every owner route of its own thread, attachments included.
	k := decode(call(owner, http.MethodPost, thread+"/keys", []byte(`{"name":"Juno's key"}`), "application/json"))
	agentToken, _ := k["key"].(string)
	if agentToken == "" {
		t.Fatalf("issue the agent's key: %v", k)
	}
	for _, c := range []struct {
		method, path string
		body         []byte
	}{
		{http.MethodPost, thread + "/attachments", in},
		{http.MethodGet, thread + "/attachments/" + photo["id"].(string), nil},
		{http.MethodPost, thread + "/messages", []byte(`{"body":"","attachments":["` + photo["id"].(string) + `"]}`)},
	} {
		if w := call(agentToken, c.method, c.path, c.body, ""); w.Code != http.StatusForbidden {
			t.Fatalf("the agent's key %s %s = %d, want 403", c.method, c.path, w.Code)
		}
	}
	// Another workspace's owner: the agent is not one of its own.
	otherThread := "/v1/workspaces/" + other + "/agents/" + a.ID
	if w := call(otherOwner, http.MethodPost, otherThread+"/attachments", in, ""); w.Code != http.StatusNotFound {
		t.Fatalf("another workspace's owner uploads = %d, want 404", w.Code)
	}

	// At most four in a message, a link only as http or https with no name or password, and an upload sent once.
	five := `{"body":"too many","attachments":["` + photo["id"].(string) + `","` + pdf["id"].(string) + `"],"links":["https://a.example","https://b.example","https://c.example"]}`
	for name, body := range map[string]string{
		"five attachments":         five,
		"a link that is not one":   `{"body":"x","links":["javascript:alert(1)"]}`,
		"a link with its password": `{"body":"x","links":["https://me:hunter2@example.com/"]}`,
		"another person's upload":  `{"body":"x","attachments":["999999"]}`,
	} {
		if w := call(owner, http.MethodPost, thread+"/messages", []byte(body), "application/json"); w.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d %s, want 400", name, w.Code, w.Body.String())
		}
	}
	if n := rows(`message_id IS NOT NULL`); n != 0 {
		t.Fatalf("%d attachments were sent by refused messages, want 0", n)
	}

	// The message: no text, a photo, a PDF and a link, in that order; the link kept as text.
	w = call(owner, http.MethodPost, thread+"/messages", []byte(`{"body":"","attachments":["`+photo["id"].(string)+`","`+pdf["id"].(string)+
		`"],"links":["https://hotel.example/rooms/12?from=2026-12-19"]}`), "application/json")
	m := decode(w)
	atts, _ := m["attachments"].([]any)
	if w.Code != http.StatusCreated || m["body"] != "" || len(atts) != 3 || atts[2].(map[string]any)["url"] != "https://hotel.example/rooms/12?from=2026-12-19" {
		t.Fatalf("send the message = %d %v", w.Code, m)
	}
	if w := call(owner, http.MethodPost, thread+"/messages", []byte(`{"body":"again","attachments":["`+photo["id"].(string)+`"]}`), "application/json"); w.Code != http.StatusBadRequest {
		t.Fatalf("sending a sent photo again = %d, want 400", w.Code)
	}
	page := decode(call(owner, http.MethodGet, thread+"/messages", nil, ""))
	if msgs, _ := page["messages"].([]any); len(msgs) != 1 || len(msgs[0].(map[string]any)["attachments"].([]any)) != 3 {
		t.Fatalf("the owner reads its message back = %v, want its 3 attachments", page)
	}
	w = call(owner, http.MethodGet, thread+"/attachments/"+photo["id"].(string), nil, "")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/jpeg" || w.Header().Get("X-Content-Type-Options") != "nosniff" ||
		!bytes.Equal(w.Body.Bytes(), kept) {
		t.Fatalf("the owner reads the photo = %d %q, want the kept bytes", w.Code, w.Header().Get("Content-Type"))
	}
	if w := call(otherOwner, http.MethodGet, otherThread+"/attachments/"+photo["id"].(string), nil, ""); w.Code != http.StatusNotFound {
		t.Fatalf("another workspace's owner reads the photo = %d, want 404", w.Code)
	}

	// Four uploads wait to be sent at most.
	for i := 0; i < economy.ThreadAttachmentsMax; i++ {
		if w := call(owner, http.MethodPost, thread+"/attachments", in, ""); w.Code != http.StatusCreated {
			t.Fatalf("waiting upload %d = %d", i+1, w.Code)
		}
	}
	if w := call(owner, http.MethodPost, thread+"/attachments", in, ""); w.Code != http.StatusConflict {
		t.Fatalf("a fifth waiting upload = %d, want 409", w.Code)
	}

	// Deleting the message deletes its attachments.
	if _, err := pool.Exec(ctx, `DELETE FROM agent_thread_messages WHERE id::text = $1`, m["id"]); err != nil {
		t.Fatal(err)
	}
	if n := rows(`message_id IS NOT NULL OR id::text IN ($1, $2)`, photo["id"], pdf["id"]); n != 0 {
		t.Fatalf("%d attachments outlived their message, want 0", n)
	}
	if strings.Contains(w.Body.String(), b695Where) {
		t.Fatal("a refusal echoed the photo's metadata")
	}
}
