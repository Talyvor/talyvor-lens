package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/mlskeys/mlskeystest"
)

// newB5073Chat is B68.55's chat (devices, delivery, the key backup, web pairing) with every other route that names a
// device mounted too: media, push, groups and group invites.
func newB5073Chat(t *testing.T, ws string) *b6855Chat {
	t.Helper()
	c := newB6855Chat(t, ws)
	mountChatMediaRoutes(c.r, c.store)
	mountChatPushRoutes(c.r, c.store)
	mountChatGroupRoutes(c.r, c.store)
	mountChatGroupInviteRoutes(c.r, c.store)
	return c
}

// bare calls the route as user with token as its Chat-Device-Token ("" for none), never the harness's own.
func b5073Bare(c *b6821Chat, user, method, path, body, token string) (int, []byte) {
	c.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Chat-Device-Token", token)
	}
	req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{WorkspaceID: c.ws, AuthMethod: auth.MethodJWT, UserID: user}))
	w := httptest.NewRecorder()
	c.r.ServeHTTP(w, req)
	return w.Code, w.Body.Bytes()
}

// B50.73 — a call naming a chat device is that device's only with a session the device opened with its own key: the
// person's linked computer, signed in as them, that names their phone's device — with no token, a made-up one or its
// own — is refused on every route that takes a device, and never reads, overwrites or deletes the phone's sealed
// backup, takes its Welcomes or moves its push token. The phone, with its own session, still does all of it.
func TestB5073_ACallNamingADeviceWithoutThatDevicesSessionIsRefused(t *testing.T) {
	t.Parallel()
	c := newB5073Chat(t, "ws-b5073-routes")
	phone, web := newB6821Device(b6822Ada), newB6821Device(b6822Ada)
	c.firstDevice(b6822Ada, phone)
	_, out := c.approve(b6822Ada, phone, c.pair(b6822Ada, web), web.key())
	web.id = out["device"].(map[string]any)["id"].(string)
	c.own(b6822Ada, web)
	if code, _, _ := c.backup(b6822Ada, http.MethodPut, phone.id, "0", []byte("the phone's sealed keys")); code != http.StatusOK {
		t.Fatalf("the phone writes its backup = %d", code)
	}

	if code, body := b5073Bare(c.b6821Chat, b6822Ada, http.MethodGet, "/v1/chat/backup?device_id="+phone.id, "", ""); code != http.StatusForbidden ||
		bytes.Contains(body, []byte("the phone's sealed keys")) {
		t.Fatalf("the computer's session reads the phone's backup naming its id, no token = %d %q; want 403 and never the bytes", code, body)
	}

	g := b6821b64(c.group)
	if code, out := c.call(b6822Ada, http.MethodPost, "/v1/chat/groups", `{"device_id":"`+phone.id+`","group_id":"`+g+`"}`); code != http.StatusCreated {
		t.Fatalf("the phone makes a group with its session = %d %v", code, out)
	}
	p := phone.id
	routes := []struct{ method, path, body string }{
		{http.MethodGet, "/v1/chat/backup?device_id=" + p, ""},
		{http.MethodPut, "/v1/chat/backup?base_version=1&device_id=" + p, "overwritten"},
		{http.MethodDelete, "/v1/chat/backup?device_id=" + p, ""},
		{http.MethodGet, "/v1/chat/devices/" + p + "/welcomes?after=0", ""},
		{http.MethodPut, "/v1/chat/devices/" + p + "/push", `{"platform":"","token":"","off":true}`},
		{http.MethodPut, "/v1/chat/devices/" + p + "/muted", `{"groups":["` + g + `"]}`},
		{http.MethodPost, "/v1/chat/groups", `{"device_id":"` + p + `","group_id":"` + b6821b64([]byte("another")) + `"}`},
		{http.MethodPost, "/v1/chat/groups/" + g + "/messages", `{"device_id":"` + p + `","message":"` + b6821b64(mlskeystest.Application(c.group, 0)) + `"}`},
		{http.MethodGet, "/v1/chat/groups/" + g + "/messages?after=0&device_id=" + p, ""},
		{http.MethodGet, "/v1/chat/groups/" + g + "?device_id=" + p, ""},
		{http.MethodGet, "/v1/chat/groups/" + g + "/events?after=0&device_id=" + p, ""},
		{http.MethodPost, "/v1/chat/groups/" + g + "/roles", `{"device_id":"` + p + `","person":"` + b6822Ada + `","role":"admin"}`},
		{http.MethodPut, "/v1/chat/groups/" + g + "/profile", `{"device_id":"` + p + `","name":"` + b6821b64([]byte("n")) + `","picture":""}`},
		{http.MethodPost, "/v1/chat/groups/" + g + "/invites", `{"device_id":"` + p + `","days":1,"uses":1}`},
		{http.MethodGet, "/v1/chat/groups/" + g + "/invites?device_id=" + p, ""},
		{http.MethodGet, "/v1/chat/groups/" + g + "/join-requests?device_id=" + p, ""},
		{http.MethodPost, "/v1/chat/media?device_id=" + p, "sealed media"},
	}
	for _, token := range []struct{ name, value string }{{"no token", ""}, {"a made-up token", "cdst_made-up"}, {"the computer's own token", c.tokens[web.id]}} {
		for _, r := range routes {
			code, body := b5073Bare(c.b6821Chat, b6822Ada, r.method, r.path, r.body, token.value)
			if code != http.StatusForbidden || !bytes.Contains(body, []byte("session")) {
				t.Errorf("%s %s naming the phone, %s = %d %s; want 403, its session missing", r.method, r.path, token.name, code, body)
			}
		}
	}

	if code, _, body := c.backup(b6822Ada, http.MethodGet, phone.id, "", nil); code != http.StatusOK || string(body) != "the phone's sealed keys" {
		t.Fatalf("the phone reads its backup with its own session = %d %q; want 200 and its bytes, untouched", code, body)
	}
	var push bool
	if err := c.pool.QueryRow(context.Background(), `SELECT push_off FROM chat_devices WHERE id = $1`, phone.id).Scan(&push); err != nil || push {
		t.Fatalf("the phone's push turned off by the computer = %v %v; want untouched", push, err)
	}
}

// B50.73 — a device opens a session only with its own key over a fresh challenge Lens issued for it, once: another
// device's signature, or its own over another device's challenge, opens none; the token lapses after
// ChatDeviceSessionTTL and ends with the device; another person never gets a challenge for it.
func TestB5073_ADeviceOpensASessionOnlyWithItsOwnKeyOnceAndItEnds(t *testing.T) {
	t.Parallel()
	c := newB5073Chat(t, "ws-b5073-session")
	phone, other := newB6821Device(b6822Ada), newB6821Device(b6822Ada)
	c.firstDevice(b6822Ada, phone)
	ch := c.challenge(b6822Ada, other)["challenge"].(string)
	if code, out := c.register(b6822Ada, other, ch, b6821Approval(phone, other, ch)); code != http.StatusCreated {
		t.Fatalf("add a second device = %d %v", code, out)
	}
	sessions := func() int {
		var n int
		if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM chat_device_sessions WHERE device_id = $1`, phone.id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := sessions()
	challenge := func(user, device string) (int, string) {
		code, out := b5073Bare(c.b6821Chat, user, http.MethodPost, "/v1/chat/devices/"+device+"/session/challenge", "", "")
		got := map[string]any{}
		_ = json.Unmarshal(out, &got)
		s, _ := got["challenge"].(string)
		return code, s
	}
	open := func(device, challenge string, signer *b6821Device, over string) (int, map[string]any) {
		sig := ed25519.Sign(signer.priv, economy.ChatDeviceSessionMessage(challenge, over))
		code, out := b5073Bare(c.b6821Chat, b6822Ada, http.MethodPost, "/v1/chat/devices/"+device+"/session",
			`{"challenge":"`+challenge+`","signature":"`+b6821b64(sig)+`"}`, "")
		got := map[string]any{}
		_ = json.Unmarshal(out, &got)
		return code, got
	}

	if code, _ := challenge("user-bea", phone.id); code != http.StatusNotFound {
		t.Fatalf("Bea asks for a challenge for Ada's phone = %d, want 404", code)
	}
	code, chal := challenge(b6822Ada, phone.id)
	if code != http.StatusOK || chal == "" {
		t.Fatalf("challenge for the phone = %d %q", code, chal)
	}
	if code, out := open(phone.id, chal, other, phone.id); code != http.StatusForbidden {
		t.Fatalf("the phone's session signed by Ada's other device = %d %v, want 403", code, out)
	}
	if code, out := open(phone.id, chal, phone, other.id); code != http.StatusForbidden {
		t.Fatalf("the phone's own signature over another device's id = %d %v, want 403", code, out)
	}
	_, otherChal := challenge(b6822Ada, other.id)
	if code, out := open(phone.id, otherChal, phone, phone.id); code != http.StatusForbidden {
		t.Fatalf("the phone signs the other device's challenge = %d %v, want 403", code, out)
	}
	if n := sessions(); n != before {
		t.Fatalf("sessions after refused opens = %d, want %d", n, before)
	}
	code, out := open(phone.id, chal, phone, phone.id)
	token, _ := out["token"].(string)
	if code != http.StatusCreated || token == "" || out["expires_at"] == nil {
		t.Fatalf("the phone signs its own challenge = %d %v, want 201 with a token", code, out)
	}
	if code, out := open(phone.id, chal, phone, phone.id); code != http.StatusForbidden {
		t.Fatalf("the same challenge again = %d %v, want 403: each is used once", code, out)
	}
	if code, body := b5073Bare(c.b6821Chat, b6822Ada, http.MethodGet, "/v1/chat/devices/"+phone.id+"/welcomes?after=0", "", token); code != http.StatusOK {
		t.Fatalf("the phone with its token = %d %s, want 200", code, body)
	}
	if code, body := b5073Bare(c.b6821Chat, "user-bea", http.MethodGet, "/v1/chat/devices/"+phone.id+"/welcomes?after=0", "", token); code != http.StatusNotFound {
		t.Fatalf("Bea's session with Ada's phone's token = %d %s, want 404", code, body)
	}

	if _, err := c.pool.Exec(context.Background(), `UPDATE chat_device_sessions SET expires_at = now() - interval '1 second' WHERE device_id = $1`, phone.id); err != nil {
		t.Fatal(err)
	}
	if code, body := b5073Bare(c.b6821Chat, b6822Ada, http.MethodGet, "/v1/chat/devices/"+phone.id+"/welcomes?after=0", "", token); code != http.StatusForbidden {
		t.Fatalf("the phone's lapsed token = %d %s, want 403", code, body)
	}
	_, chal = challenge(b6822Ada, other.id)
	_, out = open(other.id, chal, other, other.id)
	token, _ = out["token"].(string)
	if code, _ := c.call(b6822Ada, http.MethodPost, "/v1/chat/devices/"+other.id+"/revoke", ""); code != http.StatusOK {
		t.Fatalf("revoke the other device = %d", code)
	}
	if code, body := b5073Bare(c.b6821Chat, b6822Ada, http.MethodGet, "/v1/chat/devices/"+other.id+"/welcomes?after=0", "", token); code != http.StatusNotFound {
		t.Fatalf("a revoked device's token = %d %s, want 404", code, body)
	}
}
