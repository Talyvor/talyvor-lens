package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
)

// b6825Chat is B68.22's chat with the key backup store mounted too.
type b6825Chat struct{ *b6822Chat }

func newB6825Chat(t *testing.T, ws string) *b6825Chat {
	t.Helper()
	c := &b6825Chat{newB6822Chat(t, ws)}
	mountChatBackupRoutes(c.r, c.store)
	return c
}

// backup calls the backup store as user from device: the code, the Chat-Backup-Version header and the body.
func (c *b6825Chat) backup(user, method, device, base string, body []byte) (int, string, []byte) {
	c.t.Helper()
	path := "/v1/chat/backup?device_id=" + device
	if base != "" {
		path += "&base_version=" + base
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	c.sign(req, "")
	req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{WorkspaceID: c.ws, AuthMethod: auth.MethodJWT, UserID: user}))
	w := httptest.NewRecorder()
	c.r.ServeHTTP(w, req)
	return w.Code, w.Header().Get(chatBackupVersionHeader), w.Body.Bytes()
}

// stored is the sealed bytes Lens holds for user (nil once deleted or never written).
func (c *b6825Chat) stored(user string) []byte {
	c.t.Helper()
	var sealed []byte
	_ = c.pool.QueryRow(context.Background(), `SELECT sealed FROM chat_key_backups WHERE user_id = $1`, user).Scan(&sealed)
	return sealed
}

// B68.25 — a device writes the person's sealed backup over version 0 and another of their devices reads exactly those
// bytes; a write over a version another device already moved on is 409 and leaves the backup as it was; deleting
// removes the bytes and an old version cannot bring them back; another person, or a device that is not the person's
// own approved one, gets 404 and never the bytes.
func TestB6825_WriteReadAStaleBaseIs409DeleteAnotherPersonIs404(t *testing.T) {
	t.Parallel()
	c := newB6825Chat(t, "ws-b6825-backup")
	devs := c.adaDevices(3)
	a, b := devs[0], devs[1]
	first, second := b6824Bytes(t, 70_000), b6824Bytes(t, 1234)

	if code, v, _ := c.backup(b6822Ada, http.MethodGet, a.id, "", nil); code != http.StatusNotFound || v != "" {
		t.Fatalf("read before any write = %d version %q; want 404 and no version", code, v)
	}
	if code, v, out := c.backup(b6822Ada, http.MethodPut, a.id, "0", first); code != http.StatusOK || v != "1" || string(out) != `{"version":1}`+"\n" {
		t.Fatalf("write over 0 = %d version %q %s; want 200 version 1", code, v, out)
	}
	if got := c.stored(b6822Ada); !bytes.Equal(got, first) {
		t.Fatalf("Lens holds %d bytes; want the %d sealed bytes as they came", len(got), len(first))
	}
	if code, v, got := c.backup(b6822Ada, http.MethodGet, b.id, "", nil); code != http.StatusOK || v != "1" || !bytes.Equal(got, first) {
		t.Fatalf("the other device reads = %d version %q, %d bytes; want 200, version 1 and the bytes written", code, v, len(got))
	}

	if code, v, _ := c.backup(b6822Ada, http.MethodPut, b.id, "0", second); code != http.StatusConflict || v != "1" {
		t.Fatalf("a second write over 0 = %d version %q; want 409 naming version 1", code, v)
	}
	if code, v, _ := c.backup(b6822Ada, http.MethodPut, b.id, "1", second); code != http.StatusOK || v != "2" {
		t.Fatalf("b writes over 1 = %d version %q; want 200 version 2", code, v)
	}
	if code, v, _ := c.backup(b6822Ada, http.MethodPut, a.id, "1", first); code != http.StatusConflict || v != "2" {
		t.Fatalf("a writes over the stale version 1 = %d version %q; want 409 naming version 2", code, v)
	}
	if got := c.stored(b6822Ada); !bytes.Equal(got, second) {
		t.Fatal("a stale write changed the backup; want b's write kept")
	}

	bob := newB6821Device("user-bob")
	c.firstDevice("user-bob", bob)
	if code, _, got := c.backup("user-bob", http.MethodGet, bob.id, "", nil); code != http.StatusNotFound || bytes.Contains(got, second) {
		t.Fatalf("another person reads = %d; want 404 and never Ada's bytes", code)
	}
	if code, _, got := c.backup("user-bob", http.MethodGet, a.id, "", nil); code != http.StatusNotFound || bytes.Contains(got, second) {
		t.Fatalf("another person naming Ada's device = %d; want 404", code)
	}
	if code, _, _ := c.backup("user-bob", http.MethodDelete, bob.id, "", nil); code != http.StatusNotFound {
		t.Fatalf("another person deletes = %d; want 404", code)
	}
	if code, _, _ := c.backup("user-bob", http.MethodPut, a.id, "2", first); code != http.StatusNotFound {
		t.Fatalf("another person writes with Ada's device = %d; want 404", code)
	}
	if code, _, _ := c.backup(b6822Ada, http.MethodGet, "cdev_never-approved", "", nil); code != http.StatusNotFound {
		t.Fatalf("a device no device of Ada's approved reads = %d; want 404", code)
	}
	if code, out := c.call(b6822Ada, http.MethodPost, "/v1/chat/devices/"+devs[2].id+"/revoke", ""); code != http.StatusOK {
		t.Fatalf("revoke = %d %v", code, out)
	}
	if code, _, got := c.backup(b6822Ada, http.MethodGet, devs[2].id, "", nil); code != http.StatusNotFound || bytes.Contains(got, second) {
		t.Fatalf("a revoked device reads = %d; want 404", code)
	}
	if got := c.stored(b6822Ada); !bytes.Equal(got, second) {
		t.Fatal("Ada's backup changed after the refused calls")
	}

	if code, v, _ := c.backup(b6822Ada, http.MethodDelete, a.id, "", nil); code != http.StatusOK || v != "3" {
		t.Fatalf("delete = %d version %q; want 200 version 3", code, v)
	}
	if got := c.stored(b6822Ada); got != nil {
		t.Fatalf("after the delete Lens holds %d bytes; want none", len(got))
	}
	if code, v, _ := c.backup(b6822Ada, http.MethodGet, b.id, "", nil); code != http.StatusNotFound || v != "3" {
		t.Fatalf("read after the delete = %d version %q; want 404 naming version 3", code, v)
	}
	if code, _, _ := c.backup(b6822Ada, http.MethodDelete, a.id, "", nil); code != http.StatusNotFound {
		t.Fatalf("delete again = %d; want 404", code)
	}
	if code, v, _ := c.backup(b6822Ada, http.MethodPut, b.id, "2", second); code != http.StatusConflict || v != "3" {
		t.Fatalf("writing back over the version before the delete = %d version %q; want 409", code, v)
	}
	if code, v, _ := c.backup(b6822Ada, http.MethodPut, b.id, "3", first); code != http.StatusOK || v != "4" {
		t.Fatalf("a fresh write over the delete = %d version %q; want 200 version 4", code, v)
	}

	tooBig := make([]byte, economy.ChatBackupMaxBytes+1)
	if code, _, _ := c.backup(b6822Ada, http.MethodPut, a.id, "4", tooBig); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("a backup past 24 MB = %d; want 413", code)
	}
}

// B68.25 — two devices writing over the same version at once: exactly one is kept, the other is 409.
func TestB6825_TwoWritesOverOneVersionOneWinsTheOther409(t *testing.T) {
	t.Parallel()
	c := newB6825Chat(t, "ws-b6825-race")
	devs := c.adaDevices(2)
	if code, _, _ := c.backup(b6822Ada, http.MethodPut, devs[0].id, "0", []byte("sealed-0")); code != http.StatusOK {
		t.Fatalf("first write = %d", code)
	}
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i, d := range devs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], _, _ = c.backup(b6822Ada, http.MethodPut, d.id, "1", []byte("sealed-from-"+strconv.Itoa(i)))
		}()
	}
	wg.Wait()
	ok, conflict := 0, 0
	for _, code := range codes {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			conflict++
		}
	}
	if ok != 1 || conflict != 1 {
		t.Fatalf("two writes over version 1 = %v; want one 200 and one 409", codes)
	}
	var version int64
	if err := c.pool.QueryRow(context.Background(), `SELECT version FROM chat_key_backups WHERE user_id = $1`, b6822Ada).Scan(&version); err != nil || version != 2 {
		t.Fatalf("version = %d, %v; want 2", version, err)
	}
}
