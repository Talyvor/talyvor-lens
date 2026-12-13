package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/mlskeys"
	"github.com/talyvor/lens/internal/mlskeys/mlskeystest"
)

// b6839Agents is B68.37's chat (Ada its admin, with Bob and Dan as members, at leaves 0, 1 and 2, epoch 2) with an
// agent each for Ada (Scout) and Bob (Rook), agents' chat keys sealed under a test keyring, and the logs captured.
type b6839Agents struct {
	*b6837Group
	logs   *bytes.Buffer
	bodies []string // every response the routes sent
}

const b6839Scout, b6839Rook = "ag-b6839-scout", "ag-b6839-rook"

func newB6839Agents(t *testing.T) *b6839Agents {
	t.Helper()
	c := &b6839Agents{b6837Group: newB6837Group(t, "ws-b6839-agents"), logs: &bytes.Buffer{}}
	ring, err := envelope.NewKeyring(bytes.Repeat([]byte{9}, envelope.KEKLen))
	if err != nil {
		t.Fatal(err)
	}
	c.store.SetChatAgentKeyring(ring)
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(c.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(before) })
	for _, a := range [][3]string{{b6839Scout, "Scout", c.ada}, {b6839Rook, "Rook", c.bob}} {
		if _, err := c.pool.Exec(context.Background(), `INSERT INTO agent_accounts (id, workspace_id, name, owner_user_id, colour, face)
			VALUES ($1, $2, $3, $4, 'cobalt', 'circle')`, a[0], c.ws, a[1], a[2]); err != nil {
			t.Fatal(err)
		}
	}
	for _, added := range []*b6821Device{c.bobDev, c.danDev} {
		if code, out := c.add(c.ada, c.adaDev, uint64(map[*b6821Device]int{c.bobDev: 0, c.danDev: 1}[added]), 0, added); code != http.StatusCreated {
			t.Fatalf("Ada adds a member = %d %v", code, out)
		}
	}
	return c
}

// ready has user's device d ask to make agent ready to add: the code and the answer.
func (c *b6839Agents) ready(user string, d *b6821Device, agent string) (int, economy.ChatAgentAdd) {
	c.t.Helper()
	code, body := c.raw(user, http.MethodPost, c.path+"/agents", `{"device_id":"`+d.id+`","agent_id":"`+agent+`"}`)
	c.bodies = append(c.bodies, body)
	var out economy.ChatAgentAdd
	_ = json.Unmarshal([]byte(body), &out)
	return code, out
}

// commit has user's device d, at leaf, commit at epoch adding the key packages adds (with their Welcome) and removing
// the leaves removes.
func (c *b6839Agents) commit(user string, d *b6821Device, epoch uint64, leaf uint32, adds [][]byte, removes []uint32) (int, map[string]any) {
	c.t.Helper()
	var welcome []byte
	if len(adds) > 0 {
		welcome = mlskeystest.Welcome(adds...)
	}
	code, out := c.post(user, d, mlskeystest.Commit(c.group, epoch, leaf, adds, removes, nil), welcome)
	raw, _ := json.Marshal(out)
	c.bodies = append(c.bodies, string(raw))
	return code, out
}

func b6839Unb64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// b6839KeyPackage is the KeyPackage an agent's key_package frames (B68.80): it must be the MLSMessage a device's
// add_members reads, and a Commit's Add carries the KeyPackage inside.
func b6839KeyPackage(t *testing.T, s string) []byte {
	t.Helper()
	b := b6839Unb64(t, s)
	if _, err := mlskeys.ReadKeyPackageMessage(b); err != nil {
		t.Fatalf("the agent's key package is not framed as a device reads one: %v", err)
	}
	return b[4:]
}

// B68.39 — only Ada adds Scout, her agent: Bob asking for it and Ada asking for Bob's Rook are 403, and Bob committing
// Scout's key package is 403 too. Scout's credential says "AI agent" and names Ada; every member reads it among the
// chat's people, a member, with its owner, and its add as an event. Scout's key adds and removes no one. Dan, a
// member, can't remove it; Ada, its owner, removes it once she is only a member, and Bob, an admin, removes it after
// she adds it again. Removed, it reads nothing of the chat, and its keys don't open for it.
func TestB6839_OnlyTheOwnerAddsTheirAgentItsKeyAddsNoOneItsOwnerOrAnAdminRemovesIt(t *testing.T) {
	c := newB6839Agents(t)
	if code, out := c.ready(c.bob, c.bobDev, b6839Scout); code != http.StatusForbidden {
		t.Fatalf("Bob makes Ada's agent ready to add = %d %+v; want 403", code, out)
	}
	if code, out := c.ready(c.ada, c.adaDev, b6839Rook); code != http.StatusForbidden {
		t.Fatalf("Ada, an admin, makes Bob's agent ready to add = %d %+v; want 403", code, out)
	}
	code, scout := c.ready(c.ada, c.adaDev, b6839Scout)
	if code != http.StatusCreated || scout.KeyPackage == "" || scout.Agent.Label != "AI agent" || scout.Agent.Owner == nil || *scout.Agent.Owner != c.adaID {
		t.Fatalf("Ada makes Scout ready to add = %d %+v; want 201, an AI agent of Ada's", code, scout)
	}
	kp := b6839KeyPackage(t, scout.KeyPackage)
	read, err := mlskeys.ReadKeyPackage(kp)
	if err != nil {
		t.Fatalf("Scout's key package doesn't read: %v", err)
	}
	if id := string(read.Credential); !strings.Contains(id, `"label":"AI agent"`) || !strings.Contains(id, `"owner_name":"Ada"`) || !strings.Contains(id, `"name":"Scout"`) {
		t.Fatalf("Scout's credential = %q; want it to say AI agent, Scout, Ada", id)
	}

	if code, out := c.commit(c.bob, c.bobDev, 2, 1, [][]byte{kp}, nil); code != http.StatusForbidden {
		t.Fatalf("Bob commits adding Ada's agent = %d %v; want 403", code, out)
	}
	if code, out := c.commit(c.ada, c.adaDev, 2, 0, [][]byte{kp}, nil); code != http.StatusCreated || out["epoch"] != float64(3) {
		t.Fatalf("Ada commits adding Scout = %d %v; want 201 at epoch 3", code, out)
	}
	code, out := c.call(c.dan, http.MethodGet, c.path+"?device_id="+url.QueryEscape(c.danDev.id), "")
	var seen bool
	for _, p := range out["people"].([]any) {
		if a, ok := p.(map[string]any)["agent"].(map[string]any); ok {
			seen = a["id"] == b6839Scout && a["label"] == "AI agent" && a["owner"] == c.adaID && p.(map[string]any)["role"] == "member"
		}
	}
	if code != http.StatusOK || !seen {
		t.Fatalf("Dan reads the chat = %d %v; want Scout among its people, an AI agent of Ada's, a member", code, out)
	}
	ctx := context.Background()
	if groups, err := c.store.ChatAgentGroups(ctx, c.ws, b6839Scout); err != nil || len(groups) != 1 || !bytes.Equal(groups[0], c.group) {
		t.Fatalf("Scout's chats = %q, %v; want this one", groups, err)
	}
	if ws, err := c.store.FetchChatAgentWelcomes(ctx, c.ws, b6839Scout, 0); err != nil || len(ws) != 1 {
		t.Fatalf("Scout's Welcomes = %d, %v; want the one that adds it", len(ws), err)
	}

	// Scout's own key: a Commit that adds or removes anyone is refused, and nothing moves.
	newcomer := newB6821Device(c.dan)
	if _, err := c.store.PostChatAgentMessage(ctx, c.ws, b6839Scout, c.group, mlskeystest.Commit(c.group, 3, 3, nil, []uint32{2}, nil)); !errors.Is(err, economy.ErrChatAgentKey) {
		t.Fatalf("Scout's key removes Dan: %v; want ErrChatAgentKey", err)
	}
	if _, err := c.store.PostChatAgentMessage(ctx, c.ws, b6839Scout, c.group,
		mlskeystest.Commit(c.group, 3, 3, [][]byte{c.keyPackage(newcomer)}, nil, nil)); !errors.Is(err, economy.ErrChatAgentKey) {
		t.Fatalf("Scout's key adds someone: %v; want ErrChatAgentKey", err)
	}
	if _, err := c.store.PostChatAgentMessage(ctx, c.ws, b6839Scout, c.group, mlskeystest.RemoveProposal(c.group, 3, 3, 2)); !errors.Is(err, economy.ErrChatAgentKey) {
		t.Fatalf("Scout's key proposes removing Dan: %v; want ErrChatAgentKey", err)
	}

	if code, out := c.commit(c.dan, c.danDev, 3, 2, nil, []uint32{3}); code != http.StatusForbidden {
		t.Fatalf("Dan, a member, removes Scout = %d %v; want 403", code, out)
	}
	for _, step := range [][3]string{{c.ada, c.bobID, "admin"}, {c.bob, c.adaID, "member"}} {
		dev := map[string]*b6821Device{c.ada: c.adaDev, c.bob: c.bobDev}[step[0]]
		if code, out := c.call(step[0], http.MethodPost, c.path+"/roles", `{"device_id":"`+dev.id+`","person":"`+step[1]+`","role":"`+step[2]+`"}`); code != http.StatusOK {
			t.Fatalf("make %s %s = %d %v", step[1], step[2], code, out)
		}
	}
	if code, out := c.commit(c.ada, c.adaDev, 3, 0, nil, []uint32{3}); code != http.StatusCreated {
		t.Fatalf("Ada, a member now, removes her own agent = %d %v; want 201", code, out)
	}
	if _, err := c.store.FetchChatAgentMessages(ctx, c.ws, b6839Scout, c.group, 0, 0); !errors.Is(err, economy.ErrChatNotMember) {
		t.Fatalf("Scout, removed, fetches the chat: %v; want ErrChatNotMember", err)
	}
	code, again := c.ready(c.ada, c.adaDev, b6839Scout)
	if code != http.StatusCreated || again.DeviceID != scout.DeviceID {
		t.Fatalf("Ada, a member, makes Scout ready again = %d %+v; want 201, the same device", code, again)
	}
	if code, out := c.commit(c.ada, c.adaDev, 4, 0, [][]byte{b6839KeyPackage(t, again.KeyPackage)}, nil); code != http.StatusCreated {
		t.Fatalf("Ada, a member, adds Scout again = %d %v; want 201", code, out)
	}
	if code, out := c.commit(c.bob, c.bobDev, 5, 1, nil, []uint32{3}); code != http.StatusCreated {
		t.Fatalf("Bob, an admin, removes Scout = %d %v; want 201", code, out)
	}
	opened := false
	if err := c.store.OpenChatAgentKeys(ctx, c.ws, b6839Scout, c.group, func(economy.ChatAgentKeys) error { opened = true; return nil }); !errors.Is(err, economy.ErrChatNotMember) || opened {
		t.Fatalf("Scout's keys for a chat it left: %v, opened %v; want ErrChatNotMember, never opened", err, opened)
	}
	code, out = c.call(c.dan, http.MethodGet, c.path+"/events?device_id="+url.QueryEscape(c.danDev.id), "")
	kinds := []string{}
	for _, e := range out["events"].([]any) {
		e := e.(map[string]any)
		if a, ok := e["agent"].(map[string]any); ok && a["id"] == b6839Scout {
			kinds = append(kinds, e["kind"].(string))
		}
	}
	if code != http.StatusOK || strings.Join(kinds, ",") != "added,removed,added,removed" {
		t.Fatalf("Dan reads Scout's events = %d %v; want added, removed, added, removed", code, kinds)
	}
}

// B68.39 — Scout, in the chat, reads only it: another chat is ErrChatNotMember and its keys don't open there. Its keys
// open for this one and are its device's; and neither its signature key nor a key package's private key is in any
// row of the database, in a log line or in a response. Bob's money instruction through it is refused, Ada's is not, and
// no posting moves. Given to Bob, it reads nothing until Bob adds it again with a credential naming him.
func TestB6839_TheAgentReadsOnlyItsChatsItsKeysAreNowhereANonOwnersMoneyInstructionIsRefused(t *testing.T) {
	c := newB6839Agents(t)
	ctx := context.Background()
	code, scout := c.ready(c.ada, c.adaDev, b6839Scout)
	if code != http.StatusCreated {
		t.Fatalf("Ada makes Scout ready = %d %+v", code, scout)
	}
	if code, out := c.commit(c.ada, c.adaDev, 2, 0, [][]byte{b6839KeyPackage(t, scout.KeyPackage)}, nil); code != http.StatusCreated {
		t.Fatalf("Ada adds Scout = %d %v", code, out)
	}
	other := []byte("talyvor-chat-ws-b6839-other")
	if code, out := c.call(c.bob, http.MethodPost, "/v1/chat/groups", `{"device_id":"`+c.bobDev.id+`","group_id":"`+b6821b64(other)+`"}`); code != http.StatusCreated {
		t.Fatalf("Bob makes another chat = %d %v", code, out)
	}
	if _, err := c.store.FetchChatAgentMessages(ctx, c.ws, b6839Scout, other, 0, 0); !errors.Is(err, economy.ErrChatNotMember) {
		t.Fatalf("Scout fetches a chat it isn't in: %v; want ErrChatNotMember", err)
	}
	opened := false
	if err := c.store.OpenChatAgentKeys(ctx, c.ws, b6839Scout, other, func(economy.ChatAgentKeys) error { opened = true; return nil }); !errors.Is(err, economy.ErrChatNotMember) || opened {
		t.Fatalf("Scout's keys for a chat it isn't in: %v, opened %v; want ErrChatNotMember", err, opened)
	}

	var secrets [][]byte
	err := c.store.OpenChatAgentKeys(ctx, c.ws, b6839Scout, c.group, func(k economy.ChatAgentKeys) error {
		read, err := mlskeys.ReadKeyPackage(b6839KeyPackage(t, scout.KeyPackage))
		if err != nil || !bytes.Equal(k.SignatureKey.Public().(ed25519.PublicKey), read.SignatureKey) || len(k.KeyPackages) != 1 {
			t.Errorf("Scout's opened keys don't match its device: %v", err)
		}
		slog.Info("the agent service", "keys", k) // a careless log line prints nothing of them
		secrets = append(secrets, append([]byte(nil), k.SignatureKey.Seed()...), append([]byte(nil), k.SignatureKey...))
		for _, p := range k.KeyPackages {
			secrets = append(secrets, append([]byte(nil), p.InitKey...), append([]byte(nil), p.EncryptionKey...))
		}
		return nil
	})
	if err != nil || len(secrets) != 4 {
		t.Fatalf("Scout's keys for its chat: %v, %d secrets; want 4", err, len(secrets))
	}
	var needles []string
	for _, s := range secrets {
		needles = append(needles, hex.EncodeToString(s), base64.StdEncoding.EncodeToString(s), base64.RawURLEncoding.EncodeToString(s))
	}
	tables, err := c.pool.Query(ctx, `SELECT quote_ident(table_name) FROM information_schema.tables
		WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for tables.Next() {
		var n string
		if err := tables.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	tables.Close()
	if len(names) < 100 {
		t.Fatalf("read %d tables; want every table of the schema", len(names))
	}
	for _, n := range names {
		rows, err := c.pool.Query(ctx, `SELECT t::text FROM `+n+` t`)
		if err != nil {
			t.Fatalf("read %s: %v", n, err)
		}
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(err)
			}
			for _, needle := range needles {
				if strings.Contains(strings.ToLower(row), strings.ToLower(needle)) {
					t.Errorf("a private key of Scout's is in a row of %s", n)
				}
			}
		}
		rows.Close()
	}
	for _, where := range append([]string{c.logs.String()}, c.bodies...) {
		for _, needle := range needles {
			if strings.Contains(strings.ToLower(where), strings.ToLower(needle)) {
				t.Errorf("a private key of Scout's is in a log line or a response")
			}
		}
	}
	if !strings.Contains(c.logs.String(), "keys=sealed") {
		t.Errorf("the agent service's log line = %q; want the keys shown as sealed", c.logs.String())
	}

	bobSays, err := c.store.PostChatMessage(economy.WithChatDeviceToken(ctx, c.tokens[c.bobDev.id]), c.bob, c.bobDev.id, c.group, mlskeystest.Application(c.group, 3), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	adaSays, err := c.store.PostChatMessage(economy.WithChatDeviceToken(ctx, c.tokens[c.adaDev.id]), c.ada, c.adaDev.id, c.group, mlskeystest.Application(c.group, 3), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	page, err := c.store.FetchChatAgentMessages(ctx, c.ws, b6839Scout, c.group, 0, 0)
	fromOwner := map[int64]bool{}
	for _, m := range page.Messages {
		fromOwner[m.Seq] = m.FromOwner
	}
	if err != nil || fromOwner[bobSays.Seq] || !fromOwner[adaSays.Seq] {
		t.Fatalf("Scout reads the chat: %v %v; want Ada's message from its owner and Bob's not", err, fromOwner)
	}
	if err := c.store.ChatAgentMoneyInstruction(ctx, c.ws, b6839Scout, c.group, bobSays.Seq); !errors.Is(err, economy.ErrChatAgentNotOwner) {
		t.Fatalf("Bob's money instruction through Scout: %v; want ErrChatAgentNotOwner", err)
	}
	if err := c.store.ChatAgentMoneyInstruction(ctx, c.ws, b6839Scout, c.group, adaSays.Seq); err != nil {
		t.Fatalf("Ada's money instruction to her own agent: %v; want it taken to its rules", err)
	}
	var postings int
	if err := c.pool.QueryRow(ctx, `SELECT count(*) FROM agent_postings WHERE account = 'agent:' || $1`, b6839Scout).Scan(&postings); err != nil || postings != 0 {
		t.Fatalf("Scout's postings = %d, %v; want none: a refused instruction moves nothing", postings, err)
	}

	// Scout passes to Bob: its credential still names Ada, so it goes silent until Bob, its owner now, removes it and
	// adds it with a new device whose credential names him.
	if _, err := c.pool.Exec(ctx, `UPDATE agent_accounts SET owner_user_id = $2 WHERE id = $1`, b6839Scout, c.bob); err != nil {
		t.Fatal(err)
	}
	if _, err := c.store.FetchChatAgentMessages(ctx, c.ws, b6839Scout, c.group, 0, 0); !errors.Is(err, economy.ErrChatAgentNotOwner) {
		t.Fatalf("Scout, now Bob's, still naming Ada, reads the chat: %v; want ErrChatAgentNotOwner", err)
	}
	if code, out := c.commit(c.bob, c.bobDev, 3, 1, nil, []uint32{3}); code != http.StatusCreated {
		t.Fatalf("Bob, its owner now, removes Scout = %d %v; want 201", code, out)
	}
	code, bobs := c.ready(c.bob, c.bobDev, b6839Scout)
	if code != http.StatusCreated || bobs.DeviceID == scout.DeviceID || bobs.Agent.Owner == nil || *bobs.Agent.Owner != c.bobID {
		t.Fatalf("Bob makes Scout ready = %d %+v; want 201, a new device naming Bob", code, bobs)
	}
}

// B68.39 after B50.73 — Scout's device proves itself as any device does, with its own key: the agent service reads its
// Welcomes and posts for it, and the session it opened for each call has ended once the call returns. No person can
// act as Scout's device, not even Ada, its owner: the person's routes don't serve it, and she can't open a session for
// it. And the proof is real: when Scout's sealed key is not the one its device registered, the agent service is refused.
func TestB6839_TheAgentsDeviceProvesItselfWithItsOwnKeyAndNoPersonCanBeIt(t *testing.T) {
	c := newB6839Agents(t)
	code, scout := c.ready(c.ada, c.adaDev, b6839Scout)
	if code != http.StatusCreated {
		t.Fatalf("Ada makes Scout ready to add = %d %+v; want 201", code, scout)
	}
	if code, out := c.commit(c.ada, c.adaDev, 2, 0, [][]byte{b6839KeyPackage(t, scout.KeyPackage)}, nil); code != http.StatusCreated {
		t.Fatalf("Ada commits adding Scout = %d %v; want 201", code, out)
	}
	ctx := context.Background()
	if ws, err := c.store.FetchChatAgentWelcomes(ctx, c.ws, b6839Scout, 0); err != nil || len(ws) != 1 {
		t.Fatalf("Scout's Welcomes = %d, %v; want the one that adds it", len(ws), err)
	}
	if _, err := c.store.PostChatAgentMessage(ctx, c.ws, b6839Scout, c.group, mlskeystest.Application(c.group, 3)); err != nil {
		t.Fatalf("Scout posts to the chat: %v; want it stored", err)
	}
	var live int
	if err := c.pool.QueryRow(ctx, `SELECT count(*) FROM chat_device_sessions WHERE device_id = $1 AND expires_at > now()`, scout.DeviceID).Scan(&live); err != nil || live != 0 {
		t.Fatalf("Scout's device sessions left open = %d, %v; want none once its calls return", live, err)
	}

	if code, out := c.call(c.ada, http.MethodGet, "/v1/chat/devices/"+scout.DeviceID+"/welcomes", ""); code == http.StatusOK {
		t.Fatalf("Ada reads Scout's Welcomes through her own session = %d %v; want refused", code, out)
	}
	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/devices/"+scout.DeviceID+"/session/challenge", ""); code == http.StatusOK {
		t.Fatalf("Ada asks to open a session for Scout's device = %d %v; want refused", code, out)
	}

	other, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.pool.Exec(ctx, `UPDATE chat_devices SET signature_key = $2 WHERE id = $1`, scout.DeviceID, []byte(other)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.store.FetchChatAgentWelcomes(ctx, c.ws, b6839Scout, 0); err == nil {
		t.Fatal("Scout's Welcomes, its sealed key not the one its device registered: served; want refused")
	}
	if _, err := c.store.PostChatAgentMessage(ctx, c.ws, b6839Scout, c.group, mlskeystest.Application(c.group, 3)); err == nil {
		t.Fatal("Scout posts, its sealed key not the one its device registered: stored; want refused")
	}
}
