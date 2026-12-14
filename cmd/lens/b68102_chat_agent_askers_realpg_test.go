package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/mcp"
	"github.com/talyvor/lens/internal/mls"
	"github.com/talyvor/lens/internal/mlskeys"
	"github.com/talyvor/lens/internal/tenant"
)

// B68.102 — a group's admin approves an agent once and picks who may ask it. Ada (its owner and the chat's admin), Bob
// (a member) and Ada's agent Nova share a chat; Carol is the admin of a chat of her own.
//   - Nova joins pending, as every agent added before B68.102 reads (no row). Bob's "Nova, what's the total?" asks no
//     model and costs nothing: Nova posts "Only Ada can ask Nova here until an admin of this group approves it.", once
//     an hour, so Bob's next question gets nothing at all. Ada's question is answered.
//   - Bob, a member, can't approve it; nor can Carol, another chat's admin, nor Nova's own key.
//   - Ada lets everyone ask it: the chat sees the change as an event, reads "everyone" on Nova, and Bob's question is
//     answered as a member's turn, offered B68.88's member tools only.
//   - Ada sets it to owner only: Bob gets "Only Ada can ask Nova here." and no turn; Ada's turn runs. Set back to
//     pending, Ada's turn still runs.
func TestB68102_AGroupsAdminApprovesAnAgentOnceAndPicksWhoMayAskIt(t *testing.T) {
	t.Parallel()
	c := newB6823People(t, "ws-b68102-askers")
	mountChatGroupRoutes(c.r, c.store)
	ctx := context.Background()
	ring, err := envelope.NewKeyring(bytes.Repeat([]byte{7}, envelope.KEKLen))
	if err != nil {
		t.Fatal(err)
	}
	c.store.SetChatAgentKeyring(ring)
	tools := mcp.New(c.pool, nil, nil, nil, nil, "test")
	tools.SetAgentBank(c.store)
	tools.SetThreads(c.store)
	tools.SetPaymentRequests(c.store)
	c.store.SetChatAgentTools(tools)
	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/contacts", `{"person":"`+c.id(c.bob)+`"}`); code != http.StatusOK {
		t.Fatalf("ask = %d %v", code, out)
	}
	if code, out := c.call(c.bob, http.MethodPost, "/v1/chat/contacts/"+c.id(c.ada)+"/accept", ""); code != http.StatusOK {
		t.Fatalf("accept = %d %v", code, out)
	}
	adaDev, bobDev, carolDev := newB6821Device(c.ada), newB6821Device(c.bob), newB6821Device(c.carol)
	c.firstDevice(c.ada, adaDev)
	c.firstDevice(c.bob, bobDev)
	c.firstDevice(c.carol, carolDev)
	ada, bob := newB6876Phone(t, adaDev), newB6876Phone(t, bobDev)

	nova, err := c.store.CreateAgent(ctx, c.ws, "Nova", c.ada)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.pool.Exec(ctx, `INSERT INTO lxc_balances (workspace_id, balance, cash_backed_ulxc) VALUES ($1, 20000000, 20000000)`, c.ws); err != nil {
		t.Fatal(err)
	}
	answersUsedUp(t, c.pool, c.ws) // B68.94: the plan's included answers are used, so a turn is paid
	if _, err := c.store.FundAgent(ctx, c.ws, nova.ID, 10_000_000); err != nil {
		t.Fatal(err)
	}
	_, key, err := tenant.NewStore(c.pool).CreateAPIKey(ctx, c.ws, "Nova's own", []string{"proxy"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.store.AttachAgentKey(ctx, c.ws, nova.ID, key.ID); err != nil {
		t.Fatal(err)
	}

	// Ada makes the chat with Bob and Nova, and doesn't pick who may ask Nova: it joins pending.
	path := "/v1/chat/groups/" + b6821b64(c.group)
	if ada.group, err = mls.CreateGroup(mls.GroupID(c.group), ada.pkg); err != nil {
		t.Fatal(err)
	}
	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/groups", `{"device_id":"`+adaDev.id+`","group_id":"`+b6821b64(c.group)+`"}`); code != http.StatusCreated {
		t.Fatalf("Ada makes the chat = %d %v", code, out)
	}
	code, body := c.raw(c.ada, http.MethodPost, path+"/agents", `{"device_id":"`+adaDev.id+`","agent_id":"`+nova.ID+`"}`)
	var ready struct {
		KeyPackage string                 `json:"key_package"`
		Agent      economy.ChatGroupAgent `json:"agent"`
	}
	if err := json.Unmarshal([]byte(body), &ready); err != nil || code != http.StatusCreated || ready.Agent.WhoMayAsk != economy.ChatAgentAskPending {
		t.Fatalf("Ada makes Nova ready to add = %d %s; want it pending", code, body)
	}
	var kps []mls.KeyPackage
	for _, framed := range [][]byte{b6839Unb64(t, ready.KeyPackage), mlskeys.KeyPackageMessage(bob.kp)} {
		kp, err := mls.UnmarshalKeyPackage(framed)
		if err != nil {
			t.Fatal(err)
		}
		kps = append(kps, *kp)
	}
	welcome, commit, err := ada.group.CreateWelcome(kps)
	if err != nil {
		t.Fatal(err)
	}
	if code, out := c.post(c.ada, adaDev, commit, welcome.Bytes()); code != http.StatusCreated {
		t.Fatalf("Ada commits adding Nova and Bob = %d %v", code, out)
	}
	if _, err := ada.group.ProcessMessage(commit); err != nil {
		t.Fatal(err)
	}
	if bob.group, err = mls.GroupFromWelcome(welcome, bob.pkg); err != nil {
		t.Fatal(err)
	}
	// whoMayAsk is who may ask Nova as Bob reads the chat.
	whoMayAsk := func() string {
		t.Helper()
		code, body := c.raw(c.bob, http.MethodGet, path+"?device_id="+bobDev.id, "")
		var g economy.ChatGroup
		if err := json.Unmarshal([]byte(body), &g); err != nil || code != http.StatusOK {
			t.Fatalf("Bob reads the chat = %d %s", code, body)
		}
		for _, p := range g.People {
			if p.Agent != nil && p.Agent.ID == nova.ID {
				return p.Agent.WhoMayAsk
			}
		}
		t.Fatalf("Bob reads no Nova in the chat: %s", body)
		return ""
	}
	var rows int
	if err := c.pool.QueryRow(ctx, `SELECT count(*) FROM chat_group_agent_askers`).Scan(&rows); err != nil || rows != 0 || whoMayAsk() != economy.ChatAgentAskPending {
		t.Fatalf("Nova with no row kept (%d, %v), as every agent added before B68.102, reads %q; want pending", rows, err, whoMayAsk())
	}

	asker := &b6888Asker{b6876Asker: b6876Asker{store: c.store}}
	route := func(string) (string, string) { return "openai", "gpt-4o" }
	if run, err := c.store.RunChatAgent(ctx, asker, route, c.ws, nova.ID, c.group); err != nil || !run.Joined || run.Turn != nil || len(run.Posted) != 2 {
		t.Fatalf("Nova joins = %+v, %v", run, err)
	}
	send := func(user string, p *b6876Phone, text string) {
		t.Helper()
		msg, err := p.group.CreateApplicationMessage([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		if code, out := c.post(user, p.d, msg, nil); code != http.StatusCreated {
			t.Fatalf("send = %d %v", code, out)
		}
	}
	balance := func() int64 {
		t.Helper()
		var b int64
		if err := c.pool.QueryRow(ctx, `SELECT COALESCE(sum(amount_ulxc), 0)::bigint FROM agent_postings WHERE account = 'agent:' || $1`, nova.ID).Scan(&b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	// pass runs Nova once and checks it asked turns model turns, its balance moved by exactly their charge, and what Bob's
	// phone opens of what it posted besides a reply is lines. It answers the turn's prompt, if any.
	pass := func(what string, turns int, lines ...string) string {
		t.Helper()
		prompts, before := len(asker.prompts), balance()
		run, err := c.store.RunChatAgent(ctx, asker, route, c.ws, nova.ID, c.group)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(asker.prompts) - prompts; got != turns || (turns == 0) != (run.Turn == nil) {
			t.Fatalf("%s: Nova asked the model %d times (%+v); want %d", what, got, run, turns)
		}
		var charged int64
		if run.Turn != nil {
			charged = run.Turn.ChargedULXC
			if run.Turn.Outcome != economy.TurnAnswered || charged <= 0 {
				t.Fatalf("%s: the turn = %+v; want answered and paid", what, run.Turn)
			}
		}
		if moved := before - balance(); moved != charged {
			t.Fatalf("%s: Nova's balance moved %d; want the turn's %d only", what, moved, charged)
		}
		var got []string
		for i, seq := range run.Posted {
			code, page := c.call(c.bob, http.MethodGet, path+"/messages?device_id="+bobDev.id+"&after="+fmt.Sprint(seq-1), "")
			msgs, _ := page["messages"].([]any)
			if code != http.StatusOK || len(msgs) == 0 {
				t.Fatalf("%s: Bob fetches = %d %v", what, code, page)
			}
			out, err := bob.group.ProcessMessage(b6839Unb64(t, msgs[0].(map[string]any)["message"].(string)))
			if err != nil {
				t.Fatalf("%s: Bob opens Nova's line: %v", what, err)
			}
			if run.Turn == nil || i < len(run.Posted)-1 {
				got = append(got, string(out.Data))
			}
		}
		if strings.Join(got, "|") != strings.Join(lines, "|") {
			t.Fatalf("%s: Nova posted %q; want %q", what, got, lines)
		}
		if turns == 0 {
			return ""
		}
		return asker.prompts[len(asker.prompts)-1]
	}
	set := func(user string, d *b6821Device, who string) (int, map[string]any) {
		t.Helper()
		return c.call(user, http.MethodPut, path+"/agents/"+nova.ID, `{"device_id":"`+d.id+`","who_may_ask":"`+who+`"}`)
	}

	// Pending: Bob's question asks nothing and costs nothing; he is told once an hour. Ada's is answered.
	pending := "Only Ada can ask Nova here until an admin of this group approves it."
	send(c.bob, bob, "Nova, what's the total?")
	pass("Bob asks a pending Nova", 0, pending)
	send(c.bob, bob, "Nova??")
	pass("Bob asks again within the hour", 0)
	send(c.ada, ada, "Nova, what's left this month?")
	pass("Ada asks her pending Nova", 1)

	// Only an admin of this chat approves it.
	if code, out := set(c.bob, bobDev, "everyone"); code != http.StatusForbidden {
		t.Fatalf("Bob, a member, lets everyone ask Nova = %d %v; want 403", code, out)
	}
	carolGroup := []byte("talyvor-chat-ws-b68102-carol")
	if code, out := c.call(c.carol, http.MethodPost, "/v1/chat/groups", `{"device_id":"`+carolDev.id+`","group_id":"`+b6821b64(carolGroup)+`"}`); code != http.StatusCreated {
		t.Fatalf("Carol makes her chat = %d %v", code, out)
	}
	if code, out := set(c.carol, carolDev, "everyone"); code != http.StatusForbidden {
		t.Fatalf("Carol, another chat's admin, lets everyone ask Nova = %d %v; want 403", code, out)
	}
	novaKey := &auth.AuthContext{WorkspaceID: c.ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: key.ID, Scopes: []string{auth.ScopeProxy}}
	if code, out := c.as(novaKey, http.MethodPut, path+"/agents/"+nova.ID, `{"device_id":"`+adaDev.id+`","who_may_ask":"everyone"}`); code != http.StatusForbidden {
		t.Fatalf("Nova's own key lets everyone ask it = %d %v; want 403", code, out)
	}
	if whoMayAsk() != economy.ChatAgentAskPending {
		t.Fatalf("Nova reads %q after the refused changes; want pending", whoMayAsk())
	}

	// Ada lets everyone ask Nova: the chat sees it, and Bob's question is a member's turn.
	if code, out := set(c.ada, adaDev, "everyone"); code != http.StatusOK || whoMayAsk() != economy.ChatAgentAskEveryone {
		t.Fatalf("Ada lets everyone ask Nova = %d %v, reads %q", code, out, whoMayAsk())
	}
	code, events := c.call(c.bob, http.MethodGet, path+"/events?device_id="+bobDev.id, "")
	list, _ := events["events"].([]any)
	if code != http.StatusOK || len(list) == 0 {
		t.Fatalf("Bob reads the chat's events = %d %v", code, events)
	}
	last := list[len(list)-1].(map[string]any)
	if last["kind"] != "agent_ask_everyone" || last["by"] != c.id(c.ada) || last["agent"].(map[string]any)["id"] != nova.ID {
		t.Fatalf("the chat's last event = %v; want Ada letting everyone ask Nova", last)
	}
	send(c.bob, bob, "Nova, what's the total?")
	prompt := pass("Bob asks Nova, everyone may", 1)
	if !strings.Contains(prompt, "Your owner did not ask you") || !strings.Contains(prompt, `"name":"service_search"`) || strings.Contains(prompt, `"name":"agent_balance"`) {
		t.Fatalf("Bob's turn read %q; want a member's turn offered the member tools only", prompt)
	}

	// Only its owner: Bob is told so, in the new words, and asks nothing; Ada's turn runs.
	if code, out := set(c.ada, adaDev, "owner"); code != http.StatusOK || whoMayAsk() != economy.ChatAgentAskOwner {
		t.Fatalf("Ada lets only herself ask Nova = %d %v", code, out)
	}
	send(c.bob, bob, "nova, hello")
	pass("Bob asks Nova, owner only", 0, "Only Ada can ask Nova here.")
	send(c.ada, ada, "Nova, thanks")
	pass("Ada asks Nova, owner only", 1)

	// Back to pending: Ada's turn still runs.
	if code, out := set(c.ada, adaDev, "pending"); code != http.StatusOK || whoMayAsk() != economy.ChatAgentAskPending {
		t.Fatalf("Ada sets Nova back to pending = %d %v", code, out)
	}
	send(c.ada, ada, "Nova, one more")
	pass("Ada asks Nova, pending again", 1)
}
