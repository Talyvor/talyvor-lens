package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/mlskeys/mlskeystest"
)

// b6824Chat is B68.22's chat with the media store mounted too.
type b6824Chat struct{ *b6822Chat }

func newB6824Chat(t *testing.T, ws string) *b6824Chat {
	t.Helper()
	c := &b6824Chat{newB6822Chat(t, ws)}
	mountChatMediaRoutes(c.r, c.store)
	return c
}

// raw sends body as user, length the Content-Length it declares (-1: none, as a stream does), and answers the code
// and the body as it came.
func (c *b6824Chat) raw(user, method, path string, body io.Reader, length int64, token string) (int, []byte) {
	c.t.Helper()
	req := httptest.NewRequest(method, path, body)
	req.ContentLength = length
	c.sign(req, "")
	if token != "" {
		req.Header.Set("Chat-Media-Token", token)
	}
	req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{WorkspaceID: c.ws, AuthMethod: auth.MethodJWT, UserID: user}))
	w := httptest.NewRecorder()
	c.r.ServeHTTP(w, req)
	return w.Code, w.Body.Bytes()
}

// upload stores data from d: the code and the answer.
func (c *b6824Chat) upload(user string, d *b6821Device, data []byte) (int, economy.ChatMediaUploaded) {
	c.t.Helper()
	code, body := c.raw(user, http.MethodPost, "/v1/chat/media?device_id="+d.id, bytes.NewReader(data), int64(len(data)), "")
	var up economy.ChatMediaUploaded
	_ = json.Unmarshal(body, &up)
	return code, up
}

// fetchMedia reads the media id from d with token.
func (c *b6824Chat) fetchMedia(user string, d *b6821Device, id, token string) (int, []byte) {
	c.t.Helper()
	return c.raw(user, http.MethodGet, "/v1/chat/media/"+id+"?"+url.Values{"device_id": {d.id}}.Encode(), nil, 0, token)
}

// postWithMedia sends an application message from d naming media.
func (c *b6824Chat) postWithMedia(user string, d *b6821Device, epoch uint64, media ...string) (int, map[string]any) {
	c.t.Helper()
	names, _ := json.Marshal(media)
	return c.call(user, http.MethodPost, "/v1/chat/groups/"+b6821b64(c.group)+"/messages",
		`{"device_id":"`+d.id+`","message":"`+b6821b64(mlskeystest.Application(c.group, epoch))+`","media":`+string(names)+`}`)
}

func b6824Bytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// B68.24 — a device uploads a photo's ciphertext and answers an id and a token; a member device of a group whose
// message named it fetches exactly those bytes; a device that is no member of that group is 403 even with the id and
// the token, a wrong token is 404, and a message names only media its sender's person uploaded.
func TestB6824_AMemberDeviceFetchesWhatAMessageNamedANonMemberIs403EvenWithTheID(t *testing.T) {
	t.Parallel()
	c := newB6824Chat(t, "ws-b6824-fetch")
	devs := c.adaDevices(3)
	a, b, outsider := devs[0], devs[1], devs[2]
	c.start(a, b)

	photo := b6824Bytes(t, 2<<20+12345) // three chunks
	code, up := c.upload(b6822Ada, a, photo)
	if code != http.StatusCreated || up.ID == "" || up.Token == "" || up.Bytes != int64(len(photo)) {
		t.Fatalf("upload = %d %+v; want 201 with an id, a token and the byte count", code, up)
	}
	if code, _ := c.fetchMedia(b6822Ada, b, up.ID, up.Token); code != http.StatusForbidden {
		t.Fatalf("a member fetching media no message named = %d; want 403", code)
	}
	if code, out := c.postWithMedia(b6822Ada, a, 1, up.ID); code != http.StatusCreated {
		t.Fatalf("a message naming the media = %d %v; want 201", code, out)
	}
	if code, got := c.fetchMedia(b6822Ada, b, up.ID, up.Token); code != http.StatusOK || !bytes.Equal(got, photo) {
		t.Fatalf("the member device fetches = %d, %d bytes; want 200 and the %d bytes uploaded", code, len(got), len(photo))
	}
	if code, got := c.fetchMedia(b6822Ada, a, up.ID, up.Token); code != http.StatusOK || !bytes.Equal(got, photo) {
		t.Fatalf("the uploading device fetches = %d; want 200 and its bytes", code)
	}
	if code, _ := c.fetchMedia(b6822Ada, outsider, up.ID, up.Token); code != http.StatusForbidden {
		t.Fatalf("a device in no group that named it, with the id and the token = %d; want 403", code)
	}
	bob := newB6821Device("user-bob")
	c.firstDevice("user-bob", bob)
	if code, _ := c.fetchMedia("user-bob", bob, up.ID, up.Token); code != http.StatusForbidden {
		t.Fatalf("another person's device with the id and the token = %d; want 403", code)
	}
	if code, _ := c.fetchMedia(b6822Ada, b, up.ID, b6821b64(b6824Bytes(t, 32))); code != http.StatusNotFound {
		t.Fatalf("a member with a wrong token = %d; want 404", code)
	}

	code, bobs := c.upload("user-bob", bob, b6824Bytes(t, 100))
	if code != http.StatusCreated {
		t.Fatalf("bob's upload = %d", code)
	}
	if code, out := c.postWithMedia(b6822Ada, a, 1, bobs.ID); code != http.StatusBadRequest {
		t.Fatalf("a message naming someone else's media = %d %v; want 400", code, out)
	}
	if code, _ := c.fetchMedia(b6822Ada, b, bobs.ID, bobs.Token); code != http.StatusForbidden {
		t.Fatalf("a member fetching media the refused message named = %d; want 403", code)
	}

	var cols int
	if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM information_schema.columns WHERE table_name = 'chat_media'
		AND column_name NOT IN ('id', 'device_id', 'token_hash', 'bytes', 'stored', 'created_at')`).Scan(&cols); err != nil || cols != 0 {
		t.Fatalf("chat_media holds %d columns beyond the id, device, token hash, byte count, stored and time (%v); want none", cols, err)
	}
}

// B68.24 — media are kept 30 days: past that a member device's fetch is 404, and the hourly sweep deletes the media
// and its bytes.
func TestB6824_ExpiryDeletesMediaAfter30Days(t *testing.T) {
	t.Parallel()
	c := newB6824Chat(t, "ws-b6824-expiry")
	devs := c.adaDevices(2)
	a, b := devs[0], devs[1]
	c.start(a, b)
	code, up := c.upload(b6822Ada, a, b6824Bytes(t, 5000))
	if code != http.StatusCreated {
		t.Fatalf("upload = %d", code)
	}
	if code, out := c.postWithMedia(b6822Ada, a, 1, up.ID); code != http.StatusCreated {
		t.Fatalf("message = %d %v", code, out)
	}
	ctx := context.Background()
	if _, err := c.pool.Exec(ctx, `UPDATE chat_media SET created_at = now() - interval '31 days'`); err != nil {
		t.Fatal(err)
	}
	if code, _ := c.fetchMedia(b6822Ada, b, up.ID, up.Token); code != http.StatusNotFound {
		t.Fatalf("a member fetching 31-day-old media = %d; want 404", code)
	}
	before := c.rows("chat_messages")
	if n, err := c.store.SweepChatDelivery(ctx); err != nil || n != 1 {
		t.Fatalf("the sweep deleted %d (%v); want the one medium", n, err)
	}
	if c.rows("chat_media") != 0 || c.rows("chat_media_chunks") != 0 || c.rows("chat_media_groups") != 0 || c.rows("chat_messages") != before {
		t.Fatal("after the sweep the media, its bytes or its naming are left, or a message went; want only the media gone")
	}
}

// B68.24 — an upload past 100 MB is 413, whether it says so or streams past it, and leaves nothing; one that would
// take the person past their storage, uploads under way included, is 409 and one that fits exactly is taken; a
// device past its calls waits.
func TestB6824_TheSizeAndStorageLimits(t *testing.T) {
	t.Parallel()
	c := newB6824Chat(t, "ws-b6824-limits")
	a := c.adaDevices(1)[0]

	if code, body := c.raw(b6822Ada, http.MethodPost, "/v1/chat/media?device_id="+a.id, strings.NewReader("x"), economy.ChatMediaMaxBytes+1, ""); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("an upload declaring 100 MB and a byte = %d %s; want 413", code, body)
	}
	stream := io.LimitReader(b6824Zeros{}, economy.ChatMediaMaxBytes+1)
	if code, body := c.raw(b6822Ada, http.MethodPost, "/v1/chat/media?device_id="+a.id, stream, -1, ""); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("an upload streaming 100 MB and a byte = %d %s; want 413", code, body)
	}
	if c.rows("chat_media") != 0 || c.rows("chat_media_chunks") != 0 {
		t.Fatal("a refused upload left rows; want none")
	}

	ctx := context.Background()
	// Earlier media, each at most 100 MB, that leave the person 10 bytes of their storage.
	used := int64(economy.ChatMediaPerPersonBytes - 10)
	for i := 0; used > 0; i++ {
		n := used
		if n > economy.ChatMediaMaxBytes {
			n = economy.ChatMediaMaxBytes
		}
		if _, err := c.pool.Exec(ctx, `INSERT INTO chat_media (id, device_id, token_hash, bytes, stored) VALUES ($1, $2, $3, $4, true)`,
			"cmed_earlier_"+strconv.Itoa(i), a.id, make([]byte, 32), n); err != nil {
			t.Fatal(err)
		}
		used -= n
	}
	if code, _ := c.upload(b6822Ada, a, b6824Bytes(t, 11)); code != http.StatusConflict {
		t.Fatalf("an upload past the person's storage = %d; want 409", code)
	}
	// An upload under way holds the room it reserved, until it is an hour old.
	if _, err := c.pool.Exec(ctx, `INSERT INTO chat_media (id, device_id, token_hash, bytes) VALUES ('cmed_under_way', $1, $2, 10)`,
		a.id, make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
	if code, _ := c.upload(b6822Ada, a, b6824Bytes(t, 10)); code != http.StatusConflict {
		t.Fatalf("an upload into the room another upload under way reserved = %d; want 409", code)
	}
	if _, err := c.pool.Exec(ctx, `UPDATE chat_media SET created_at = now() - interval '61 minutes' WHERE id = 'cmed_under_way'`); err != nil {
		t.Fatal(err)
	}
	if code, up := c.upload(b6822Ada, a, b6824Bytes(t, 10)); code != http.StatusCreated || up.Bytes != 10 {
		t.Fatalf("an upload that fills the storage exactly = %d %+v; want 201", code, up)
	}

	if _, err := c.pool.Exec(ctx, `INSERT INTO chat_delivery_calls (device_id, minute, calls) VALUES ($1, date_trunc('minute', now()), $2)
		ON CONFLICT (device_id, minute) DO UPDATE SET calls = $2`, a.id, economy.ChatDeliveryPerMinute); err != nil {
		t.Fatal(err)
	}
	if code, _ := c.upload(b6822Ada, a, b6824Bytes(t, 1)); code != http.StatusTooManyRequests {
		t.Fatalf("an upload past the minute's calls = %d; want 429", code)
	}
}

type b6824Zeros struct{}

func (b6824Zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
