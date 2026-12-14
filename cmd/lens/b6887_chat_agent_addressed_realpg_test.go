package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/mls"
	"github.com/talyvor/lens/internal/mlskeys"
	"github.com/talyvor/lens/internal/tenant"
)

// B68.87 — an agent in a group answers only when someone writes its name. Ada (its owner), Bob and Ada's agent Nova
// share a chat. Bob's "see you at 5" and Ada's "ok" ask nothing: no turn, nothing charged, the cursor moved on. "Nova,
// what's the total?" asks one turn and one charge; so does "@NOVA"; "Novak said hi" asks none; three addressing lines
// in one pass make one turn, one reply and one charge, with those three marked as what it was asked. In a chat of only
// Ada and Nova every one of Ada's lines is answered. Nova's own lines never start a turn.
func TestB6887_AnAgentInAGroupAnswersOnlyWhenSomeoneWritesItsName(t *testing.T) {
	t.Parallel()
	c := newB6823People(t, "ws-b6887-named")
	mountChatGroupRoutes(c.r, c.store)
	ctx := context.Background()
	ring, err := envelope.NewKeyring(bytes.Repeat([]byte{7}, envelope.KEKLen))
	if err != nil {
		t.Fatal(err)
	}
	c.store.SetChatAgentKeyring(ring)
	if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/contacts", `{"person":"`+c.id(c.bob)+`"}`); code != http.StatusOK {
		t.Fatalf("ask = %d %v", code, out)
	}
	if code, out := c.call(c.bob, http.MethodPost, "/v1/chat/contacts/"+c.id(c.ada)+"/accept", ""); code != http.StatusOK {
		t.Fatalf("accept = %d %v", code, out)
	}
	adaDev, bobDev := newB6821Device(c.ada), newB6821Device(c.bob)
	c.firstDevice(c.ada, adaDev)
	c.firstDevice(c.bob, bobDev)
	ada, bob := newB6876Phone(t, adaDev), newB6876Phone(t, bobDev)

	nova, err := c.store.CreateAgent(ctx, c.ws, "Nova", c.ada)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.pool.Exec(ctx, `INSERT INTO lxc_balances (workspace_id, balance, cash_backed_ulxc) VALUES ($1, 20000000, 20000000)`, c.ws); err != nil {
		t.Fatal(err)
	}
	answersUsedUp(t, c.pool, c.ws) // B68.94: the plan's included answers are used, so the agent pays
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

	// start makes a chat on Ada's phone with Nova and, when given, Bob, and lets Nova join it (its first two lines).
	start := func(others ...*b6876Phone) {
		t.Helper()
		var err error
		if ada.group, err = mls.CreateGroup(mls.GroupID(c.group), ada.pkg); err != nil {
			t.Fatal(err)
		}
		if code, out := c.call(c.ada, http.MethodPost, "/v1/chat/groups", `{"device_id":"`+adaDev.id+`","group_id":"`+b6821b64(c.group)+`"}`); code != http.StatusCreated {
			t.Fatalf("Ada makes the chat = %d %v", code, out)
		}
		code, body := c.raw(c.ada, http.MethodPost, "/v1/chat/groups/"+b6821b64(c.group)+"/agents", `{"device_id":"`+adaDev.id+`","agent_id":"`+nova.ID+`","who_may_ask":"everyone"}`)
		if code != http.StatusCreated {
			t.Fatalf("Ada makes Nova ready to add = %d %s", code, body)
		}
		var ready struct {
			KeyPackage string `json:"key_package"`
		}
		if err := json.Unmarshal([]byte(body), &ready); err != nil {
			t.Fatal(err)
		}
		framed := [][]byte{b6839Unb64(t, ready.KeyPackage)}
		for _, o := range others {
			framed = append(framed, mlskeys.KeyPackageMessage(o.kp))
		}
		var kps []mls.KeyPackage
		for _, f := range framed {
			kp, err := mls.UnmarshalKeyPackage(f)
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
			t.Fatalf("Ada commits adding Nova = %d %v", code, out)
		}
		if _, err := ada.group.ProcessMessage(commit); err != nil {
			t.Fatal(err)
		}
		for _, o := range others {
			if o.group, err = mls.GroupFromWelcome(welcome, o.pkg); err != nil {
				t.Fatal(err)
			}
		}
	}
	send := func(user string, p *b6876Phone, text string) int64 {
		t.Helper()
		msg, err := p.group.CreateApplicationMessage([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		code, out := c.post(user, p.d, msg, nil)
		if code != http.StatusCreated {
			t.Fatalf("send = %d %v", code, out)
		}
		return int64(out["seq"].(float64))
	}
	asker := &b6876Asker{store: c.store}
	route := func(string) (string, string) { return "openai", "gpt-4o" }
	statement := func() []economy.AgentStatementLine {
		t.Helper()
		lines, err := c.store.AgentStatement(ctx, c.ws, nova.ID, 200)
		if err != nil {
			t.Fatal(err)
		}
		return lines
	}
	// pass runs Nova once and checks it asked turns turns (each one charge on its statement) and moved its cursor to
	// last; it answers the prompt of the turn it asked, if any.
	pass := func(what string, turns int, last int64) string {
		t.Helper()
		prompts, before := len(asker.prompts), statement()
		run, err := c.store.RunChatAgent(ctx, asker, route, c.ws, nova.ID, c.group)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(asker.prompts) - prompts; got != turns || (turns == 0) != (run.Turn == nil) {
			t.Fatalf("%s: Nova asked %d turns (%+v); want %d", what, got, run, turns)
		}
		if turns > 0 && (run.Turn.Outcome != economy.TurnAnswered || run.Turn.ChargedULXC <= 0) {
			t.Fatalf("%s: the turn = %+v; want answered and charged", what, run.Turn)
		}
		// The ledger: no turn, no new line; a turn, new lines netting its charge, one of them the line it names.
		after := statement()
		var net int64
		named := false
		for _, l := range after[:len(after)-len(before)] {
			net += l.AmountULXC
			named = named || (run.Turn != nil && l.EntryID == run.Turn.EntryID)
		}
		if (turns == 0 && len(after) != len(before)) || (turns > 0 && (net != -run.Turn.ChargedULXC || !named)) {
			t.Fatalf("%s: Nova's new statement lines net %d (%+v); want the turn's charge only", what, net, after[:len(after)-len(before)])
		}
		var cursor int64
		if err := c.pool.QueryRow(ctx, `SELECT cursor_seq FROM chat_agent_group_states WHERE group_id = $1`, c.group).Scan(&cursor); err != nil || cursor != last {
			t.Fatalf("%s: Nova's cursor = %d (%v); want %d", what, cursor, err, last)
		}
		if turns == 0 {
			return ""
		}
		return asker.prompts[len(asker.prompts)-1]
	}

	// The group: Nova joins and says, once, that it answers when someone writes its name. Nothing asked it yet.
	start(bob)
	run, err := c.store.RunChatAgent(ctx, asker, route, c.ws, nova.ID, c.group)
	if err != nil || !run.Joined || run.Turn != nil || len(run.Posted) != 2 || len(asker.prompts) != 0 {
		t.Fatalf("Nova joins = %+v, %v; want its two first lines and no turn", run, err)
	}
	want := []string{fmt.Sprintf(economy.ChatAgentFirstLine, "Nova"), "Nova answers when someone writes its name."}
	for i, seq := range run.Posted {
		code, page := c.call(c.bob, http.MethodGet, "/v1/chat/groups/"+b6821b64(c.group)+"/messages?device_id="+bobDev.id+"&after="+fmt.Sprint(seq-1), "")
		msgs, _ := page["messages"].([]any)
		if code != http.StatusOK || len(msgs) == 0 {
			t.Fatalf("Bob fetches = %d %v", code, page)
		}
		out, err := bob.group.ProcessMessage(b6839Unb64(t, msgs[0].(map[string]any)["message"].(string)))
		if err != nil || string(out.Data) != want[i] {
			t.Fatalf("Bob opens Nova's line %d = %q, %v; want %q", i, out.Data, err, want[i])
		}
	}
	last := run.Posted[1]
	pass("Nova's own lines", 0, last)

	send(c.bob, bob, "see you at 5")
	last = send(c.ada, ada, "ok")
	pass("people talking to each other", 0, last)

	last = send(c.bob, bob, "Nova, what's the total?")
	prompt := pass("Nova, what's the total?", 1, last)
	if !strings.Contains(prompt, `"asked":true,"at":`) || strings.Count(prompt, `"asked":true`) != 1 || !strings.Contains(prompt, `"text":"see you at 5"`) {
		t.Fatalf("the model read %q; want Bob's question asked, the chat before it there for the details", prompt)
	}

	last = send(c.ada, ada, "@NOVA")
	pass("@NOVA", 1, last)

	last = send(c.bob, bob, "Novak said hi")
	pass("Novak said hi", 0, last)

	send(c.ada, ada, "nova, book Lune for Friday")
	send(c.bob, bob, "and thanks nova")
	send(c.ada, ada, "lunch?")
	last = send(c.bob, bob, "Nová: for four, please")
	prompt = pass("three addressing lines in one pass", 1, last)
	if strings.Count(prompt, `"asked":true`) != 3 || !strings.Contains(prompt, `"text":"lunch?"`) {
		t.Fatalf("the model read %q; want the three addressing lines asked in one turn, Ada's lunch line there too", prompt)
	}
	for _, l := range strings.Split(prompt, "\n") {
		if strings.Contains(l, `"text":"lunch?"`) && strings.Contains(l, `"asked":true`) {
			t.Fatalf("Ada's %q is marked asked; it doesn't name Nova", l)
		}
	}

	// A chat of only Ada and Nova: every line of Ada's is answered.
	c.group = []byte("talyvor-chat-ws-b6887-solo")
	start()
	run, err = c.store.RunChatAgent(ctx, asker, route, c.ws, nova.ID, c.group)
	if err != nil || !run.Joined || run.Turn != nil {
		t.Fatalf("Nova joins the chat with Ada = %+v, %v", run, err)
	}
	last = send(c.ada, ada, "what's left this month?")
	pass("Ada alone with Nova", 1, last)
	last = send(c.ada, ada, "ok")
	pass("Ada alone with Nova, again", 1, last)
}
