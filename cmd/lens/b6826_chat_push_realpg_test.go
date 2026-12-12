package main

import (
	"context"
	"maps"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/talyvor/lens/internal/mlskeys/mlskeystest"
	"github.com/talyvor/lens/internal/nativepush"
)

// b6826Pusher stands in for APNs and FCM: it keeps each push Lens hands the phone push path.
type b6826Pusher struct {
	mu   sync.Mutex
	sent []b6826Push
}

type b6826Push struct {
	platform, token string
	m               nativepush.Message
}

func (p *b6826Pusher) Send(_ context.Context, platform, token string, m nativepush.Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, b6826Push{platform, token, m})
	return nil
}

// settle waits until at least want pushes went, and a moment more for any that should not have, and answers them all.
func (p *b6826Pusher) settle(want int) []b6826Push {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		p.mu.Lock()
		n := len(p.sent)
		p.mu.Unlock()
		if n >= want {
			break
		}
	}
	time.Sleep(300 * time.Millisecond)
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]b6826Push(nil), p.sent...)
}

const (
	b6826AdaToken   = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"
	b6826PhoneToken = "b1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"
	b6826TabToken   = "fcm-token:APA91bH_b6826-registration.token"
)

// B68.26 — Ada's messages reach Bob's phone and tablet as one push each per burst, carrying only "New message": no
// sender, no chat, no words. A device that fetched is pushed again for the next message; Ada's own device, a device
// that muted the chat and one that turned chat pushes off get none, and a Commit pushes nobody.
func TestB6826_OnePushPerBurstNoContentNoneWhenMutedOrTurnedOff(t *testing.T) {
	c := newB6823People(t, "ws-b6826-push")
	pusher := &b6826Pusher{}
	c.store.SetNativePush(pusher)
	mountChatPushRoutes(c.r, c.store)
	adaID, bobID := c.id(c.ada), c.id(c.bob)
	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/contacts", `{"person":"`+bobID+`"}`); code != http.StatusOK {
		t.Fatalf("Ada asks Bob = %d %v", code, out)
	}
	if code, out := c.call(c.bob, http.MethodPost, "/v1/chat/contacts/"+adaID+"/accept", ""); code != http.StatusOK {
		t.Fatalf("Bob accepts = %d %v", code, out)
	}
	adaDev, phone, tablet := newB6821Device(c.ada), newB6821Device(c.bob), newB6821Device(c.bob)
	c.firstDevice(c.ada, adaDev)
	c.firstDevice(c.bob, phone)
	ch := c.challenge(c.bob, tablet)["challenge"].(string)
	if code, out := c.register(c.bob, tablet, ch, b6821Approval(phone, tablet, ch)); code != http.StatusCreated {
		t.Fatalf("Bob's tablet = %d %v", code, out)
	}
	setPush := func(user string, d *b6821Device, body string) (int, map[string]any) {
		return c.call(user, http.MethodPut, "/v1/chat/devices/"+d.id+"/push", body)
	}
	for _, s := range []struct {
		user string
		d    *b6821Device
		body string
	}{{c.ada, adaDev, `{"platform":"ios","token":"` + b6826AdaToken + `"}`}, {c.bob, phone, `{"platform":"ios","token":"` + b6826PhoneToken + `"}`},
		{c.bob, tablet, `{"platform":"android","token":"` + b6826TabToken + `"}`}} {
		if code, out := setPush(s.user, s.d, s.body); code != http.StatusOK || out["on"] != true {
			t.Fatalf("push token %s = %d %v; want 200, on", s.body, code, out)
		}
	}
	if code, out := setPush(c.ada, phone, `{"platform":"ios","token":"`+b6826AdaToken+`"}`); code != http.StatusNotFound {
		t.Fatalf("Ada sets a token on Bob's phone = %d %v; want 404", code, out)
	}

	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/groups", `{"device_id":"`+adaDev.id+`","group_id":"`+b6821b64(c.group)+`"}`); code != http.StatusCreated {
		t.Fatalf("make the chat = %d %v", code, out)
	}
	kpPhone, kpTablet := c.keyPackage(phone), c.keyPackage(tablet)
	if code, out := c.post(c.ada, adaDev, mlskeystest.Commit(c.group, 0, 0, [][]byte{kpPhone, kpTablet}, nil, nil), mlskeystest.Welcome(kpPhone, kpTablet)); code != http.StatusCreated {
		t.Fatalf("Ada adds Bob's devices = %d %v", code, out)
	}
	if got := pusher.settle(0); len(got) != 0 {
		t.Fatalf("a Commit pushed %d; want none", len(got))
	}

	// A burst of three is one push to each of Bob's devices, and none to Ada's own.
	for range 3 {
		if code, out := c.post(c.ada, adaDev, mlskeystest.Application(c.group, 1), nil); code != http.StatusCreated {
			t.Fatalf("Ada's message = %d %v", code, out)
		}
	}
	got := pusher.settle(2)
	tokens := map[string]string{}
	for _, p := range got {
		tokens[p.token] = p.platform
		if p.m.Title != "" || p.m.Body != "New message" || p.m.Category != "" || p.m.Collapse != "chat" ||
			!maps.Equal(p.m.Data, map[string]string{"type": "chat_message"}) {
			t.Fatalf("the push carries %+v; want only \"New message\", collapsed as chat", p.m)
		}
	}
	if len(got) != 2 || tokens[b6826PhoneToken] != "ios" || tokens[b6826TabToken] != "android" {
		t.Fatalf("a burst of three pushed %+v; want one to Bob's phone and one to his tablet, none to Ada", got)
	}

	// The phone fetched, so the next message pushes it again; the tablet has not, so its push still stands.
	if code, seqs := c.fetchAs(c.bob, phone, 0); code != http.StatusOK || len(seqs) != 3 {
		t.Fatalf("Bob's phone fetches %d %v; want Ada's three", code, seqs)
	}
	if code, out := c.post(c.ada, adaDev, mlskeystest.Application(c.group, 1), nil); code != http.StatusCreated {
		t.Fatalf("Ada's message = %d %v", code, out)
	}
	if got := pusher.settle(3); len(got) != 3 || got[2].token != b6826PhoneToken {
		t.Fatalf("after the phone fetched, a new message pushed %+v; want one more, to the phone only", got)
	}

	// The phone mutes the chat and the tablet turns chat pushes off: once both fetched, a message pushes neither.
	if code, out := c.call(c.bob, http.MethodPut, "/v1/chat/devices/"+phone.id+"/muted", `{"groups":["`+b6821b64(c.group)+`"]}`); code != http.StatusOK || out["muted"] != float64(1) {
		t.Fatalf("the phone mutes the chat = %d %v; want 1 muted", code, out)
	}
	if code, out := setPush(c.bob, tablet, `{"platform":"android","token":"`+b6826TabToken+`","off":true}`); code != http.StatusOK || out["on"] != false {
		t.Fatalf("the tablet turns chat pushes off = %d %v; want off", code, out)
	}
	c.fetchAs(c.bob, phone, 0)
	c.fetchAs(c.bob, tablet, 0)
	if code, out := c.post(c.ada, adaDev, mlskeystest.Application(c.group, 1), nil); code != http.StatusCreated {
		t.Fatalf("Ada's message = %d %v", code, out)
	}
	if got := pusher.settle(3); len(got) != 3 {
		t.Fatalf("a muted chat and a device with chat pushes off were pushed %+v; want nothing more", got[3:])
	}
}
