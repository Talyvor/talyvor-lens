package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/talyvor/lens/internal/alerts"
	"github.com/talyvor/lens/internal/catalog"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/router"
	"github.com/talyvor/lens/internal/workspace"
)

// B68.90 — an agent's reply turn on Anthropic is routed, as the agent service routes it, to Haiku 5.5, Sonnet 5.5 or
// Opus 5.5, and the agent's account is charged that model's catalog price for the turn's usage — less than the 4.x
// model the tier used to send it to.
func TestB6890_AReplyTurnOnAnthropicIsChargedAtTheNewerModelsPrice(t *testing.T) {
	pool := agentBankDB(t)
	ctx := context.Background()
	store := economy.NewDualTokenStore(nil, pool, nil)
	p, _, _ := newLoggingProxy(t, workspace.LoggingFull)
	p.router = nil
	p.SetAgentSpender(store, func() bool { return true })
	p.SetReservation(func() bool { return true }, func() int { return 4096 })
	var mu sync.Mutex
	var asked []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		asked = append(asked, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_b6890","type":"message","role":"assistant",`+
			`"content":[{"type":"text","text":"Booked for Tuesday."}],"stop_reason":"end_turn",`+
			`"usage":{"input_tokens":10000,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":100}}`)
	}))
	t.Cleanup(upstream.Close)
	p.anthropicURL = upstream.URL

	const ws, fund = "ws-log", int64(10_000_000)
	seamFund(t, pool, ws, 100_000_000)
	answersUsedUp(t, pool, ws) // B68.94: the plan's included answers are used, so the agent pays
	var key string
	if err := pool.QueryRow(ctx, `INSERT INTO workspace_api_keys (workspace_id, key_hash, key_prefix, scopes) VALUES ($1, 'h6890', 'p', '{proxy}')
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
	// The route the agent service uses (cmd/lens newThreadReplier): the model router, provider anthropic, no named model.
	var routed router.RoutingDecision
	route := func(prompt string) (string, string) {
		routed = router.New().Route(ctx, "anthropic", "", prompt)
		return routed.Provider, routed.Model
	}

	owner, err := store.PostThreadMessage(ctx, ws, agent.ID, economy.ThreadOwner, "user-owner", "Book the Lisbon print run for Tuesday.")
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.AnswerInThread(ctx, p, route, ws, agent.ID, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Outcome != economy.TurnAnswered || turn.Reply == nil || len(asked) != 1 {
		t.Fatalf("the turn = %+v after %d model calls, want one answer", turn, len(asked))
	}
	was := map[string]string{"claude-haiku-5-5": "claude-haiku-4-5", "claude-sonnet-5-5": "claude-sonnet-4-6", "claude-opus-5-5": "claude-opus-4-6"}[routed.Model]
	if was == "" || !strings.Contains(asked[0], `"model":"`+routed.Model+`"`) {
		t.Fatalf("the %s tier sent the turn to %q (asked %s), want Haiku, Sonnet or Opus 5.5", routed.CostTier, routed.Model, asked[0])
	}
	price := func(model string) int64 {
		usd, _ := alerts.CostUSDResolved(model, catalog.PurposeCharge, 10000, 0, 0, 100)
		return economy.ChargeULXC(usd)
	}
	want, before := price(routed.Model), price(was)
	if turn.ChargedULXC != want || want >= before {
		t.Fatalf("the turn on %s charged %d µLXC, want its catalog price %d (below the %d µLXC %s cost)",
			routed.Model, turn.ChargedULXC, want, before, was)
	}
	// The ledger: the agent's new statement lines are exactly that charge.
	lines, err := store.AgentStatement(ctx, ws, agent.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	var net int64
	for _, l := range lines {
		if l.Kind != "fund" {
			net += l.AmountULXC
		}
	}
	if -net != want {
		t.Fatalf("the agent's statement moved %d µLXC for the turn, want -%d: %+v", net, want, lines)
	}
}
