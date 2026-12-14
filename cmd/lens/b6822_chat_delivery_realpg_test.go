package main

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/mlskeys"
	"github.com/talyvor/lens/internal/mlskeys/mlskeystest"
)

// b6822Chat is B68.21's workspace with the delivery service mounted too, and Ada's chat devices.
type b6822Chat struct {
	*b6821Chat
	store *economy.DualTokenStore
	group []byte
}

const b6822Ada = "user-ada"

func newB6822Chat(t *testing.T, ws string) *b6822Chat {
	t.Helper()
	c := &b6822Chat{b6821Chat: newB6821Chat(t, ws), group: []byte("talyvor-chat-" + ws)}
	c.store = economy.NewDualTokenStore(nil, c.pool, nil)
	mountChatDeliveryRoutes(c.r, c.store)
	return c
}

// devices adds n chat devices of Ada's: the first with the passkey, each later one approved by the first.
func (c *b6822Chat) adaDevices(n int) []*b6821Device {
	c.t.Helper()
	out := []*b6821Device{newB6821Device(b6822Ada)}
	c.firstDevice(b6822Ada, out[0])
	for range n - 1 {
		d := newB6821Device(b6822Ada)
		ch := c.challenge(b6822Ada, d)["challenge"].(string)
		if code, body := c.register(b6822Ada, d, ch, b6821Approval(out[0], d, ch)); code != http.StatusCreated {
			c.t.Fatalf("add a device = %d %v", code, body)
		}
		out = append(out, d)
	}
	return out
}

func (c *b6822Chat) keyPackage(d *b6821Device) []byte {
	return mlskeystest.KeyPackage(d.priv, d.cred, false, time.Now().Add(90*24*time.Hour))
}

// post sends message (and welcome) from d to the group.
func (c *b6822Chat) post(user string, d *b6821Device, message, welcome []byte) (int, map[string]any) {
	c.t.Helper()
	body := `{"device_id":"` + d.id + `","message":"` + b6821b64(message) + `"`
	if welcome != nil {
		body += `,"welcome":"` + b6821b64(welcome) + `"`
	}
	return c.call(user, http.MethodPost, "/v1/chat/groups/"+b6821b64(c.group)+"/messages", body+`}`)
}

// fetch reads d's messages after after: their sequence numbers and bodies.
func (c *b6822Chat) fetch(d *b6821Device, after int) (int, []int, []string) {
	c.t.Helper()
	q := url.Values{"device_id": {d.id}, "after": {strconv.Itoa(after)}}
	code, out := c.call(b6822Ada, http.MethodGet, "/v1/chat/groups/"+b6821b64(c.group)+"/messages?"+q.Encode(), "")
	var seqs []int
	var bodies []string
	if msgs, ok := out["messages"].([]any); ok {
		for _, m := range msgs {
			seqs = append(seqs, int(m.(map[string]any)["seq"].(float64)))
			bodies = append(bodies, m.(map[string]any)["message"].(string))
		}
	}
	return code, seqs, bodies
}

// start makes the group on a and adds b at epoch 0, with its Welcome.
func (c *b6822Chat) start(a, b *b6821Device) {
	c.t.Helper()
	if code, out := c.call(b6822Ada, http.MethodPost, "/v1/chat/groups", `{"device_id":"`+a.id+`","group_id":"`+b6821b64(c.group)+`"}`); code != http.StatusCreated {
		c.t.Fatalf("make the group = %d %v", code, out)
	}
	kp := c.keyPackage(b)
	if code, out := c.post(b6822Ada, a, mlskeystest.Commit(c.group, 0, 0, [][]byte{kp}, nil, nil), mlskeystest.Welcome(kp)); code != http.StatusCreated || out["epoch"] != float64(1) {
		c.t.Fatalf("commit adding the second device = %d %v; want 201 at epoch 1", code, out)
	}
}

func (c *b6822Chat) rows(table string) int {
	c.t.Helper()
	var n int
	if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		c.t.Fatal(err)
	}
	return n
}

// B68.22 — two member devices exchange messages, each fetching them in order; the added one finds its Welcome; a
// device that is no member can neither post nor fetch; someone the sender may not chat with is not added; and once a
// Commit removes a device it fetches that Commit and nothing after, and posts nothing.
func TestB6822_TwoDevicesExchangeInOrderANonMemberIsRefusedARemovedDeviceGetsNothingNew(t *testing.T) {
	t.Parallel()
	c := newB6822Chat(t, "ws-b6822-exchange")
	devs := c.adaDevices(3)
	a, b, outsider := devs[0], devs[1], devs[2]
	c.start(a, b)

	code, out := c.call(b6822Ada, http.MethodGet, "/v1/chat/devices/"+b.id+"/welcomes", "")
	if ws, _ := out["welcomes"].([]any); code != http.StatusOK || len(ws) != 1 {
		t.Fatalf("the added device's welcomes = %d %v; want its one Welcome", code, out)
	}
	if code, out := c.call(b6822Ada, http.MethodGet, "/v1/chat/devices/"+a.id+"/welcomes", ""); len(out["welcomes"].([]any)) != 0 {
		t.Fatalf("the committer's welcomes = %d %v; want none", code, out)
	}

	hello, reply := mlskeystest.Application(c.group, 1), mlskeystest.Application(c.group, 1)
	if code, out := c.post(b6822Ada, a, hello, nil); code != http.StatusCreated || out["seq"] != float64(2) {
		t.Fatalf("first message = %d %v; want 201 as seq 2", code, out)
	}
	if code, out := c.post(b6822Ada, b, reply, nil); code != http.StatusCreated || out["seq"] != float64(3) {
		t.Fatalf("reply = %d %v; want 201 as seq 3", code, out)
	}
	if code, seqs, bodies := c.fetch(b, 0); code != http.StatusOK || len(seqs) != 2 || seqs[0] != 2 || seqs[1] != 3 ||
		bodies[0] != b6821b64(hello) || bodies[1] != b6821b64(reply) {
		t.Fatalf("the added device fetches %d %v; want the two messages after it joined, in order", code, seqs)
	}
	if code, seqs, _ := c.fetch(a, 0); code != http.StatusOK || len(seqs) != 3 || seqs[0] != 1 || seqs[2] != 3 {
		t.Fatalf("the first device fetches %d %v; want its commit and the two messages, in order", code, seqs)
	}

	if code, out := c.post(b6822Ada, outsider, mlskeystest.Application(c.group, 1), nil); code != http.StatusForbidden {
		t.Fatalf("a non-member posts = %d %v; want 403", code, out)
	}
	if code, seqs, _ := c.fetch(outsider, 0); code != http.StatusForbidden || len(seqs) != 0 {
		t.Fatalf("a non-member fetches = %d %v; want 403", code, seqs)
	}
	bob := newB6821Device("user-bob")
	c.firstDevice("user-bob", bob)
	bobKP := c.keyPackage(bob)
	if code, out := c.post(b6822Ada, a, mlskeystest.Commit(c.group, 1, 0, [][]byte{bobKP}, nil, nil), mlskeystest.Welcome(bobKP)); code != http.StatusForbidden {
		t.Fatalf("adding a stranger's device = %d %v; want 403", code, out)
	}

	if code, out := c.post(b6822Ada, a, mlskeystest.Commit(c.group, 1, 0, nil, []uint32{1}, nil), nil); code != http.StatusCreated || out["epoch"] != float64(2) {
		t.Fatalf("commit removing the second device = %d %v; want 201 at epoch 2", code, out)
	}
	if code, out := c.post(b6822Ada, a, mlskeystest.Application(c.group, 2), nil); code != http.StatusCreated || out["seq"] != float64(5) {
		t.Fatalf("a message after the removal = %d %v; want 201 as seq 5", code, out)
	}
	if code, seqs, _ := c.fetch(b, 3); code != http.StatusOK || len(seqs) != 1 || seqs[0] != 4 {
		t.Fatalf("the removed device fetches %d %v; want only the commit that removed it (seq 4)", code, seqs)
	}
	if code, out := c.post(b6822Ada, b, mlskeystest.Application(c.group, 2), nil); code != http.StatusForbidden {
		t.Fatalf("the removed device posts = %d %v; want 403", code, out)
	}
}

// B68.22 — two Commits for one epoch: the first wins and moves the epoch on, the other is 409 and its app commits
// again at the new epoch; a Commit naming a proposal by reference removes the member who proposed leaving.
func TestB6822_TwoCommitsForOneEpochOneWinsTheOther409(t *testing.T) {
	t.Parallel()
	c := newB6822Chat(t, "ws-b6822-epoch")
	devs := c.adaDevices(4)
	a, b, third, fourth := devs[0], devs[1], devs[2], devs[3]
	c.start(a, b)

	kp3, kp4 := c.keyPackage(third), c.keyPackage(fourth)
	commits := []struct {
		dev     *b6821Device
		leaf    uint32
		kp      []byte
		created bool
	}{{dev: a, leaf: 0, kp: kp3}, {dev: b, leaf: 1, kp: kp4}}
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range commits {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cm := commits[i]
			codes[i], _ = c.post(b6822Ada, cm.dev, mlskeystest.Commit(c.group, 1, cm.leaf, [][]byte{cm.kp}, nil, nil), mlskeystest.Welcome(cm.kp))
		}()
	}
	wg.Wait()
	won := 0
	for i, code := range codes {
		switch code {
		case http.StatusCreated:
			won++
			commits[i].created = true
		case http.StatusConflict:
		default:
			t.Fatalf("commit %d = %d; want 201 or 409", i, code)
		}
	}
	if won != 1 {
		t.Fatalf("two commits for epoch 1 = %v; want one 201 and one 409", codes)
	}
	loser := commits[0]
	if commits[0].created {
		loser = commits[1]
	}
	if code, _ := c.post(b6822Ada, loser.dev, mlskeystest.Commit(c.group, 1, loser.leaf, [][]byte{loser.kp}, nil, nil), mlskeystest.Welcome(loser.kp)); code != http.StatusConflict {
		t.Fatalf("the late commit again at epoch 1 = %d; want 409", code)
	}
	if code, out := c.post(b6822Ada, loser.dev, mlskeystest.Commit(c.group, 2, loser.leaf, [][]byte{loser.kp}, nil, nil), mlskeystest.Welcome(loser.kp)); code != http.StatusCreated || out["epoch"] != float64(3) {
		t.Fatalf("the late commit merged and sent at epoch 2 = %d %v; want 201 at epoch 3", code, out)
	}

	// The second device proposes leaving; the first commits the proposal by its reference.
	leave := mlskeystest.RemoveProposal(c.group, 3, 1, 1)
	if code, out := c.post(b6822Ada, b, leave, nil); code != http.StatusCreated {
		t.Fatalf("a remove proposal = %d %v", code, out)
	}
	read, err := mlskeys.ReadMessage(leave)
	if err != nil {
		t.Fatal(err)
	}
	if code, out := c.post(b6822Ada, a, mlskeystest.Commit(c.group, 3, 0, nil, nil, [][]byte{read.ProposalRef}), nil); code != http.StatusCreated || out["removed"] != float64(1) {
		t.Fatalf("commit of the proposal by reference = %d %v; want 201 removing one", code, out)
	}
	if code, out := c.post(b6822Ada, b, mlskeystest.Application(c.group, 4), nil); code != http.StatusForbidden {
		t.Fatalf("the device that left posts = %d %v; want 403", code, out)
	}
}

// B68.22 — a message goes once every member device has fetched past it, and after 30 days whether or not; a Welcome
// once its device fetched past it; a device past its calls for the minute waits.
func TestB6822_RetentionDeletesFetchedMessages(t *testing.T) {
	t.Parallel()
	c := newB6822Chat(t, "ws-b6822-retention")
	devs := c.adaDevices(2)
	a, b := devs[0], devs[1]
	c.start(a, b)
	for range 2 {
		if code, out := c.post(b6822Ada, a, mlskeystest.Application(c.group, 1), nil); code != http.StatusCreated {
			t.Fatalf("message = %d %v", code, out)
		}
	}
	if n := c.rows("chat_messages"); n != 3 {
		t.Fatalf("%d messages stored; want the commit and two", n)
	}
	c.fetch(a, 3) // the first device has all three; the second joined by the commit, so never needs it
	if n := c.rows("chat_messages"); n != 2 {
		t.Fatalf("%d messages after one device fetched; want the commit gone and the two the other has not fetched kept", n)
	}
	if _, seqs, _ := c.fetch(b, 0); len(seqs) != 2 {
		t.Fatalf("the second device fetches %v; want its two", seqs)
	}
	c.fetch(b, 3) // and now the second
	if n := c.rows("chat_messages"); n != 0 {
		t.Fatalf("%d messages after every member device fetched them; want none", n)
	}

	if code, out := c.post(b6822Ada, a, mlskeystest.Application(c.group, 1), nil); code != http.StatusCreated {
		t.Fatalf("message = %d %v", code, out)
	}
	ctx := context.Background()
	if _, err := c.pool.Exec(ctx, `UPDATE chat_messages SET created_at = now() - interval '31 days'`); err != nil {
		t.Fatal(err)
	}
	if n, err := c.store.SweepChatDelivery(ctx); err != nil || n != 1 || c.rows("chat_messages") != 0 {
		t.Fatalf("the sweep deleted %d (%v); want the 31-day-old message gone", n, err)
	}

	if code, out := c.call(b6822Ada, http.MethodGet, "/v1/chat/devices/"+b.id+"/welcomes", ""); code != http.StatusOK || len(out["welcomes"].([]any)) != 1 {
		t.Fatalf("the second device's welcomes = %d %v; want its one", code, out)
	}
	_, out := c.call(b6822Ada, http.MethodGet, "/v1/chat/devices/"+b.id+"/welcomes", "")
	id := int(out["welcomes"].([]any)[0].(map[string]any)["id"].(float64))
	if code, out := c.call(b6822Ada, http.MethodGet, "/v1/chat/devices/"+b.id+"/welcomes?after="+strconv.Itoa(id), ""); code != http.StatusOK ||
		len(out["welcomes"].([]any)) != 0 || c.rows("chat_welcomes") != 0 {
		t.Fatalf("welcomes after the fetched one = %d %v; want none left", code, out)
	}

	if _, err := c.pool.Exec(ctx, `INSERT INTO chat_delivery_calls (device_id, minute, calls) VALUES ($1, date_trunc('minute', now()), $2)
		ON CONFLICT (device_id, minute) DO UPDATE SET calls = $2`, a.id, economy.ChatDeliveryPerMinute); err != nil {
		t.Fatal(err)
	}
	if code, out := c.post(b6822Ada, a, mlskeystest.Application(c.group, 1), nil); code != http.StatusTooManyRequests {
		t.Fatalf("a call past the minute's limit = %d %v; want 429", code, out)
	}
}
