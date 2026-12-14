package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/workspace"
)

// B68.3 — the owner writes to an agent and the agent answers once, through the real proxy as its own key: the agent's
// account pays for the turn (its new statement lines are the turn's charge; the workspace's own balance does not move),
// one agent message is kept with the model's answer, and the model read only this agent's thread. Paused, the agent's
// rules refuse the next turn: no reply, nothing charged, and the owner's message keeps the line saying its limits
// stopped it. Resumed, a turn the model fails writes no reply and costs nothing.
func TestB683_TheAgentAnswersItsOwnerOnceAndItsAccountPays(t *testing.T) {
	pool := agentBankDB(t)
	ctx := context.Background()
	store := economy.NewDualTokenStore(nil, pool, nil)
	p, _, _ := newLoggingProxy(t, workspace.LoggingFull)
	p.router = nil
	p.SetAgentSpender(store, func() bool { return true })
	p.SetReservation(func() bool { return true }, func() int { return 4096 })
	var mu sync.Mutex
	var asked []string
	down := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		asked = append(asked, string(b))
		failing := down
		mu.Unlock()
		if failing {
			http.Error(w, `{"error":{"message":"overloaded"}}`, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Booked for Tuesday, inside my rules."}}],`+
			`"usage":{"prompt_tokens":10000,"completion_tokens":100}}`)
	}))
	t.Cleanup(upstream.Close)
	p.openAIURL = upstream.URL

	const ws, fund = "ws-log", int64(10_000_000)
	seamFund(t, pool, ws, 100_000_000)
	answersUsedUp(t, pool, ws) // B68.94: the plan's included answers are used, so the agent pays
	var key string
	if err := pool.QueryRow(ctx, `INSERT INTO workspace_api_keys (workspace_id, key_hash, key_prefix, scopes) VALUES ($1, 'h683', 'p', '{proxy}')
		RETURNING id::text`, ws).Scan(&key); err != nil {
		t.Fatal(err)
	}
	agent, err := store.CreateAgent(ctx, ws, "Juno", "user-owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, ws, agent.ID, key); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FundAgent(ctx, ws, agent.ID, fund); err != nil {
		t.Fatal(err)
	}
	other, err := store.CreateAgent(ctx, ws, "Pixel", "user-owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PostThreadMessage(ctx, ws, other.ID, economy.ThreadOwner, "user-owner", "Pixel's own secret plan"); err != nil {
		t.Fatal(err)
	}
	book0, err := store.AgentBook(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	route := func(string) (string, string) { return "openai", "gpt-4o" }
	agentMessages := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_thread_messages WHERE agent_id = $1 AND author = 'agent'`, agent.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	owner, err := store.PostThreadMessage(ctx, ws, agent.ID, economy.ThreadOwner, "user-owner", "Book the Lisbon print run. "+strings.Repeat("Under £500. ", 300))
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.AnswerInThread(ctx, p, route, ws, agent.ID, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Outcome != economy.TurnAnswered || turn.Reply == nil || turn.Reply.Author != economy.ThreadAgent ||
		turn.Reply.AuthorID != agent.ID || turn.Reply.Body != "Booked for Tuesday, inside my rules." || agentMessages() != 1 {
		t.Fatalf("the turn = %+v with %d agent messages, want one reply by the agent with the model's answer", turn, agentMessages())
	}
	if len(asked) != 1 || !strings.Contains(asked[0], "Book the Lisbon print run.") || !strings.Contains(asked[0], "Juno") ||
		strings.Contains(asked[0], "Pixel") {
		t.Fatalf("the model read %d prompts: %q, want one with Juno's own thread and nothing of Pixel's", len(asked), asked)
	}
	// The ledger: the agent's new lines are what the turn says it cost, the first of them the line it names.
	lines, err := store.AgentStatement(ctx, ws, agent.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	var net int64
	named := false
	for _, l := range lines {
		if l.Kind == "fund" {
			continue
		}
		net += l.AmountULXC
		named = named || (l.EntryID == turn.EntryID && (l.Kind == "hold" || l.Kind == "spend"))
	}
	if turn.ChargedULXC <= 0 || turn.ChargedULXC != -net || !named || lines[0].BalanceAfterULXC != fund-turn.ChargedULXC {
		t.Fatalf("the turn took %d µLXC naming line %s; the agent's statement after its funding: %+v", turn.ChargedULXC, turn.EntryID, lines)
	}
	book1, err := store.AgentBook(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if book1.UnallocatedULXC != book0.UnallocatedULXC {
		t.Fatalf("the agent's turn moved the workspace's own balance: %d → %d", book0.UnallocatedULXC, book1.UnallocatedULXC)
	}

	// Paused, its rules refuse the turn: no reply, no new line, and the owner's message says its limits stopped it.
	if err := store.PauseAgent(ctx, ws, agent.ID, "nightly check"); err != nil {
		t.Fatal(err)
	}
	second, err := store.PostThreadMessage(ctx, ws, agent.ID, economy.ThreadOwner, "user-owner", "And the posters?")
	if err != nil {
		t.Fatal(err)
	}
	turn, err = store.AnswerInThread(ctx, p, route, ws, agent.ID, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Outcome != economy.TurnStopped || turn.Reply != nil || turn.ChargedULXC != 0 || agentMessages() != 1 || len(asked) != 1 {
		t.Fatalf("the paused agent's turn = %+v with %d agent messages and %d model calls, want stopped with no reply and no call",
			turn, agentMessages(), len(asked))
	}
	after, err := store.AgentStatement(ctx, ws, agent.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(lines) {
		t.Fatalf("the refused turn wrote statement lines: %d → %d", len(lines), len(after))
	}
	page, err := store.ThreadMessages(ctx, ws, agent.ID, "user-owner", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if m := page.Messages[0]; m.ID != second.ID || m.Stopped != "Juno’s limits stopped its reply." {
		t.Fatalf("the owner's newest message = %+v, want it kept with the line that Juno's limits stopped its reply", m)
	}
	if m := page.Messages[1]; m.Author != economy.ThreadAgent || m.Stopped != "" {
		t.Fatalf("the reply before it = %+v", m)
	}

	// Resumed, a turn the model fails: no reply, and the agent's balance is where it was.
	if err := store.ResumeAgent(ctx, ws, agent.ID); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	down = true
	mu.Unlock()
	third, err := store.PostThreadMessage(ctx, ws, agent.ID, economy.ThreadOwner, "user-owner", "Are you there?")
	if err != nil {
		t.Fatal(err)
	}
	turn, err = store.AnswerInThread(ctx, p, route, ws, agent.ID, third.ID)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Outcome != economy.TurnFailed || turn.Reply != nil || turn.ChargedULXC != 0 || agentMessages() != 1 {
		t.Fatalf("the failed turn = %+v with %d agent messages, want failed with no reply and no charge", turn, agentMessages())
	}
	final, err := store.AgentStatement(ctx, ws, agent.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if final[0].BalanceAfterULXC != fund+net {
		t.Fatalf("after the failed turn the agent holds %d, want %d", final[0].BalanceAfterULXC, fund+net)
	}
	page, err = store.ThreadMessages(ctx, ws, agent.ID, "user-owner", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	if m := page.Messages[0]; m.ID != third.ID || m.Stopped != "Juno could not answer this message." {
		t.Fatalf("the owner's message after the failed turn = %+v", m)
	}
}
