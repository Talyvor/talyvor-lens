package main

import (
	"context"
	"crypto/ed25519"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/mlskeys"
	"github.com/talyvor/lens/internal/workspace"
)

// b6885Devices is the chat's member devices as user's device d reads them: the code and each device by its id.
func (c *b6839Agents) b6885Devices(user string, d *b6821Device) (int, map[string]map[string]any) {
	c.t.Helper()
	code, out := c.call(user, http.MethodGet, c.path+"/devices?device_id="+url.QueryEscape(d.id), "")
	devices := map[string]map[string]any{}
	if ds, ok := out["devices"].([]any); ok {
		for _, d := range ds {
			d := d.(map[string]any)
			devices[d["device_id"].(string)] = d
		}
	}
	return code, devices
}

// B68.85 — the phone trusts a group's members only by the devices Lens registered, so a member reads every live member
// device of the chat: the people's with their person, and Scout's, Ada's agent, with its agent and owner, each with
// the credential and signature key it was registered with. Eve, outside the chat, is in no answer and reads none
// (403). Dan, removed, is gone from the list. Scout's add answers the signature key its device holds, Dan's Welcome
// names its chat, and the chat names each person with their chat name and handle.
func TestB6885_AMemberReadsTheChatsLiveMemberDevicesAnAgentsWithItsOwnerNoOutsiderANonMemberIs403(t *testing.T) {
	c := newB6839Agents(t)
	ctx := context.Background()
	eve := workspace.FirstAccountID("test|" + c.ws + "-eve")
	if code, out := c.call(eve, http.MethodPut, "/v1/chat/me", `{"handle":"eve","name":"Eve"}`); code != http.StatusOK {
		t.Fatalf("Eve takes a handle = %d %v", code, out)
	}
	eveDev := newB6821Device(eve)
	c.firstDevice(eve, eveDev)

	code, out := c.call(c.dan, http.MethodGet, "/v1/chat/devices/"+c.danDev.id+"/welcomes", "")
	ws, _ := out["welcomes"].([]any)
	if code != http.StatusOK || len(ws) != 1 || ws[0].(map[string]any)["group_id"] != b6821b64(c.group) {
		t.Fatalf("Dan's Welcomes = %d %v; want the one that added him, naming this chat", code, out)
	}

	code, scout := c.ready(c.ada, c.adaDev, b6839Scout)
	var registered []byte
	if err := c.pool.QueryRow(ctx, `SELECT signature_key FROM chat_devices WHERE id = $1`, scout.DeviceID).Scan(&registered); err != nil {
		t.Fatal(err)
	}
	kp := b6839KeyPackage(t, scout.KeyPackage)
	read, err := mlskeys.ReadKeyPackage(kp)
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusCreated || len(registered) != ed25519.PublicKeySize || scout.SignatureKey != b6821b64(registered) ||
		scout.SignatureKey != b6821b64(read.SignatureKey) {
		t.Fatalf("Ada makes Scout ready = %d %+v; want 201 with the signature key its device was registered with", code, scout)
	}
	if code, out := c.commit(c.ada, c.adaDev, 2, 0, [][]byte{kp}, nil); code != http.StatusCreated {
		t.Fatalf("Ada adds Scout = %d %v", code, out)
	}

	code, devices := c.b6885Devices(c.dan, c.danDev)
	if code != http.StatusOK || len(devices) != 4 {
		t.Fatalf("Dan reads the chat's devices = %d %v; want 200, Ada's, Bob's, Dan's and Scout's", code, devices)
	}
	for _, p := range []struct {
		dev    *b6821Device
		person string
	}{{c.adaDev, c.adaID}, {c.bobDev, c.bobID}, {c.danDev, c.danID}} {
		d := devices[p.dev.id]
		if d == nil || d["person"] != p.person || d["agent"] != nil || d["credential"] != b6821b64(p.dev.cred) || d["signature_key"] != b6821b64(p.dev.key()) {
			t.Fatalf("device %s = %v; want person %s with its credential and signature key", p.dev.id, d, p.person)
		}
	}
	d := devices[scout.DeviceID]
	a, _ := d["agent"].(map[string]any)
	if d == nil || d["person"] != nil || a == nil || a["id"] != b6839Scout || a["owner"] != c.adaID || a["label"] != "AI agent" ||
		d["credential"] != scout.Credential || d["signature_key"] != scout.SignatureKey {
		t.Fatalf("Scout's device = %v; want no person, Scout an AI agent of Ada's, its credential and signature key", d)
	}
	if _, in := devices[eveDev.id]; in {
		t.Fatalf("the chat's devices hold Eve's, who is outside it: %v", devices)
	}
	if code, devices := c.b6885Devices(eve, eveDev); code != http.StatusForbidden || len(devices) != 0 {
		t.Fatalf("Eve, outside the chat, reads its devices = %d %v; want 403", code, devices)
	}

	code, out = c.call(c.ada, http.MethodGet, c.path+"?device_id="+url.QueryEscape(c.adaDev.id), "")
	named := 0
	for _, p := range out["people"].([]any) {
		p := p.(map[string]any)
		want := map[string][2]string{c.adaID: {"Ada", "ada"}, c.bobID: {"Bob", "bob.j"}, c.danID: {"Dan", "dan"}}
		person, _ := p["person"].(string)
		if w, ok := want[person]; ok && p["name"] == w[0] && p["handle"] == w[1] {
			named++
		}
	}
	if code != http.StatusOK || named != 3 {
		t.Fatalf("Ada reads the chat = %d %v; want Ada, Bob and Dan each with their chat name and handle", code, out)
	}

	if code, out := c.commit(c.ada, c.adaDev, 3, 0, nil, []uint32{2}); code != http.StatusCreated {
		t.Fatalf("Ada removes Dan = %d %v", code, out)
	}
	if code, devices := c.b6885Devices(c.ada, c.adaDev); code != http.StatusOK || len(devices) != 3 || devices[c.danDev.id] != nil {
		t.Fatalf("Ada reads the devices after removing Dan = %d %v; want Ada's, Bob's and Scout's", code, devices)
	}
	if code, _ := c.b6885Devices(c.dan, c.danDev); code != http.StatusForbidden {
		t.Fatalf("Dan, removed, reads the chat's devices = %d; want 403", code)
	}
	for _, secret := range []string{b6821b64(c.group), scout.SignatureKey, b6821b64(c.bobDev.key())} {
		if strings.Contains(c.logs.String(), secret) {
			t.Fatalf("the logs name a chat or a key (%q); want counts only", secret)
		}
	}
}
