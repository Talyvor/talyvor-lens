package main

import (
	"context"
	"crypto/ed25519"
	"net/http"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/economy"
)

// b6855Chat is B68.25's chat (devices, delivery and the key backup) with the web pairing routes mounted too.
type b6855Chat struct{ *b6825Chat }

func newB6855Chat(t *testing.T, ws string) *b6855Chat {
	t.Helper()
	c := &b6855Chat{newB6825Chat(t, ws)}
	mountChatWebPairingRoutes(c.r, c.store)
	return c
}

// pair asks, as user's web with web's fresh keys, for a pairing, and answers its id.
func (c *b6855Chat) pair(user string, web *b6821Device) string {
	c.t.Helper()
	code, out := c.call(user, http.MethodPost, "/v1/chat/web-pairings",
		`{"ciphersuite":1,"signature_key":"`+b6821b64(web.key())+`","credential":"`+b6821b64(web.cred)+`"}`)
	if code != http.StatusCreated || out["status"] != "waiting" {
		c.t.Fatalf("ask for a pairing = %d %v", code, out)
	}
	return out["pairing_id"].(string)
}

// approve is user's phone device phone approving pairingID, signed over key (the web's key, as the QR code held it).
func (c *b6855Chat) approve(user string, phone *b6821Device, pairingID string, key []byte) (int, map[string]any) {
	c.t.Helper()
	sig := ed25519.Sign(phone.priv, economy.ChatWebLinkMessage(pairingID, key))
	return c.call(user, http.MethodPost, "/v1/chat/web-pairings/"+pairingID+"/approve",
		`{"device_id":"`+phone.id+`","signature":"`+b6821b64(sig)+`"}`)
}

// live is the kinds of user's live chat devices, oldest first.
func (c *b6855Chat) live(user string) []string {
	c.t.Helper()
	rows, err := c.pool.Query(context.Background(), `SELECT kind FROM chat_devices WHERE user_id = $1 AND revoked_at IS NULL ORDER BY added_at, id`, user)
	if err != nil {
		c.t.Fatal(err)
	}
	defer rows.Close()
	kinds := []string{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			c.t.Fatal(err)
		}
		kinds = append(kinds, k)
	}
	return kinds
}

// B68.55 — the web asks for a pairing, the phone reads it and approves it with its device's signature over the pairing
// and the web's key: the web is linked as a device of kind web, listed on the phone, once. The same pairing again is 410.
func TestB6855_AScanAndTheSignedApprovalLinkTheWebOnce(t *testing.T) {
	t.Parallel()
	c := newB6855Chat(t, "ws-b6855-link")
	phone, web := newB6821Device(b6822Ada), newB6821Device(b6822Ada)
	c.firstDevice(b6822Ada, phone)
	pairing := c.pair(b6822Ada, web)

	code, read := c.call(b6822Ada, http.MethodGet, "/v1/chat/web-pairings/"+pairing, "")
	if code != http.StatusOK || read["signature_key"] != b6821b64(web.key()) || read["status"] != "waiting" || read["asked_at"] == nil {
		t.Fatalf("the phone reads the scanned pairing = %d %v", code, read)
	}
	code, out := c.approve(b6822Ada, phone, pairing, web.key())
	if code != http.StatusCreated {
		t.Fatalf("approve with the phone's signature = %d %v", code, out)
	}
	dev := out["device"].(map[string]any)
	if dev["kind"] != "web" || dev["approved_by_device"] != phone.id {
		t.Fatalf("linked device = %v, want kind web approved by the phone", dev)
	}
	if got := c.live(b6822Ada); len(got) != 2 || got[1] != "web" {
		t.Fatalf("live devices = %v, want [app web]", got)
	}
	code, list := c.call(b6822Ada, http.MethodGet, "/v1/chat/devices", "")
	if devs := list["devices"].([]any); code != http.StatusOK || len(devs) != 2 || devs[1].(map[string]any)["kind"] != "web" {
		t.Fatalf("the phone's device list = %d %v, want the web listed", code, list)
	}
	if code, read = c.call(b6822Ada, http.MethodGet, "/v1/chat/web-pairings/"+pairing, ""); read["status"] != "linked" || read["device_id"] != dev["id"] {
		t.Fatalf("the web waiting on its pairing = %d %v, want linked with its device id", code, read)
	}
	if code, out = c.approve(b6822Ada, phone, pairing, web.key()); code != http.StatusGone {
		t.Fatalf("the same pairing approved again = %d %v, want 410", code, out)
	}
	if got := c.live(b6822Ada); len(got) != 2 {
		t.Fatalf("live devices after a reused pairing = %v, want still 2", got)
	}
}

// B68.55 — a pairing whose 2 minutes are over links never.
func TestB6855_AnExpiredPairingIsRefused(t *testing.T) {
	t.Parallel()
	c := newB6855Chat(t, "ws-b6855-expired")
	phone, web := newB6821Device(b6822Ada), newB6821Device(b6822Ada)
	c.firstDevice(b6822Ada, phone)
	pairing := c.pair(b6822Ada, web)
	if _, err := c.pool.Exec(context.Background(), `UPDATE chat_web_pairings SET expires_at = now() - interval '1 second' WHERE id = $1`, pairing); err != nil {
		t.Fatal(err)
	}
	if code, out := c.approve(b6822Ada, phone, pairing, web.key()); code != http.StatusGone {
		t.Fatalf("approve an expired pairing = %d %v, want 410", code, out)
	}
	if _, read := c.call(b6822Ada, http.MethodGet, "/v1/chat/web-pairings/"+pairing, ""); read["status"] != "expired" {
		t.Fatalf("expired pairing reads %v", read)
	}
	if got := c.live(b6822Ada); len(got) != 1 {
		t.Fatalf("live devices = %v, want the phone alone", got)
	}
}

// B68.55 — the web never links without the person's own phone signing over that pairing and the web's key: unsigned, a
// signature over another key, another person's phone, and a linked computer are each refused.
func TestB6855_TheWebNeverLinksWithoutThePhonesSignature(t *testing.T) {
	t.Parallel()
	c := newB6855Chat(t, "ws-b6855-signed")
	const bob = "user-bob"
	phone, web, other := newB6821Device(b6822Ada), newB6821Device(b6822Ada), newB6821Device(b6822Ada)
	bobPhone := newB6821Device(bob)
	c.firstDevice(b6822Ada, phone)
	c.firstDevice(bob, bobPhone)
	pairing := c.pair(b6822Ada, web)

	if code, out := c.call(b6822Ada, http.MethodPost, "/v1/chat/web-pairings/"+pairing+"/approve", `{"device_id":"`+phone.id+`","signature":"AAAA"}`); code != http.StatusForbidden {
		t.Fatalf("approve with no real signature = %d %v, want 403", code, out)
	}
	if code, out := c.approve(b6822Ada, phone, pairing, other.key()); code != http.StatusForbidden {
		t.Fatalf("approve signed over a key the QR code did not hold = %d %v, want 403", code, out)
	}
	if code, out := c.approve(bob, bobPhone, pairing, web.key()); code != http.StatusNotFound {
		t.Fatalf("another person's phone approving = %d %v, want 404", code, out)
	}
	if code, out := c.call(bob, http.MethodGet, "/v1/chat/web-pairings/"+pairing, ""); code != http.StatusNotFound {
		t.Fatalf("another person reading the pairing = %d %v, want 404", code, out)
	}
	if got := c.live(b6822Ada); len(got) != 1 {
		t.Fatalf("live devices after refused approvals = %v, want the phone alone", got)
	}

	// Linked, the web approves neither another computer nor a new device: only a phone does.
	if code, out := c.approve(b6822Ada, phone, pairing, web.key()); code != http.StatusCreated {
		t.Fatalf("approve with the phone = %d %v", code, out)
	} else {
		web.id = out["device"].(map[string]any)["id"].(string)
	}
	second := newB6821Device(b6822Ada)
	if code, out := c.approve(b6822Ada, web, c.pair(b6822Ada, second), second.key()); code != http.StatusForbidden {
		t.Fatalf("a linked computer approving another = %d %v, want 403", code, out)
	}
	ch := c.challenge(b6822Ada, second)["challenge"].(string)
	if code, out := c.register(b6822Ada, second, ch, b6821Approval(web, second, ch)); code != http.StatusForbidden {
		t.Fatalf("a linked computer approving a new device = %d %v, want 403", code, out)
	}
}

// B68.55 — removing the web on the phone takes it out at once; a linked computer never restores the key backup.
func TestB6855_RemovingTheWebOnThePhoneTakesItOutAndItNeverRestoresTheBackup(t *testing.T) {
	t.Parallel()
	c := newB6855Chat(t, "ws-b6855-remove")
	phone, web := newB6821Device(b6822Ada), newB6821Device(b6822Ada)
	c.firstDevice(b6822Ada, phone)
	_, out := c.approve(b6822Ada, phone, c.pair(b6822Ada, web), web.key())
	web.id = out["device"].(map[string]any)["id"].(string)
	c.own(b6822Ada, web) // B50.73: the computer with its own session, so the 403 below is the backup's refusal
	before := out["version"].(float64)

	if code, _, _ := c.backup(b6822Ada, http.MethodPut, phone.id, "0", []byte("sealed")); code != http.StatusOK {
		t.Fatalf("the phone writes the backup = %d", code)
	}
	if code, _, body := c.backup(b6822Ada, http.MethodGet, web.id, "", nil); code != http.StatusForbidden || !strings.Contains(string(body), "linked computer") {
		t.Fatalf("the linked computer restores the backup = %d %s, want 403", code, body)
	}

	code, list := c.call(b6822Ada, http.MethodPost, "/v1/chat/devices/"+web.id+"/revoke", "")
	if code != http.StatusOK || list["version"].(float64) <= before {
		t.Fatalf("remove the web on the phone = %d %v, want the list version moved on", code, list)
	}
	if got := c.live(b6822Ada); len(got) != 1 || got[0] != "app" {
		t.Fatalf("live devices after removing the web = %v, want the phone alone", got)
	}
}

// B68.55 — the web is never the person's only device: no pairing without a phone, and removing the last phone removes
// the linked computer with it.
func TestB6855_TheWebCantBeTheOnlyDevice(t *testing.T) {
	t.Parallel()
	c := newB6855Chat(t, "ws-b6855-only")
	phone, web := newB6821Device(b6822Ada), newB6821Device(b6822Ada)
	code, out := c.call(b6822Ada, http.MethodPost, "/v1/chat/web-pairings",
		`{"ciphersuite":1,"signature_key":"`+b6821b64(web.key())+`","credential":"`+b6821b64(web.cred)+`"}`)
	if code != http.StatusConflict {
		t.Fatalf("ask for a pairing with no phone = %d %v, want 409", code, out)
	}

	c.firstDevice(b6822Ada, phone)
	if code, out := c.approve(b6822Ada, phone, c.pair(b6822Ada, web), web.key()); code != http.StatusCreated {
		t.Fatalf("link the web = %d %v", code, out)
	}
	if code, out := c.call(b6822Ada, http.MethodPost, "/v1/chat/devices/"+phone.id+"/revoke", ""); code != http.StatusOK {
		t.Fatalf("remove the phone = %d %v", code, out)
	}
	if got := c.live(b6822Ada); len(got) != 0 {
		t.Fatalf("live devices after the last phone went = %v, want none: the web goes with it", got)
	}
}
