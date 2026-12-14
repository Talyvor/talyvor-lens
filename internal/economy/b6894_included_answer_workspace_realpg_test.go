package economy

import (
	"context"
	"testing"
)

// B68.94 — an included answer is its own account's: carried to another account's agent's hold, it is refused there (that
// agent is held and pays as any call), and stays unclaimed.
func TestB6894_AnIncludedAnswerIsNotTakenByAnotherAccount(t *testing.T) {
	pool := supplyPool(t)
	ctx := context.Background()
	s := NewDualTokenStore(nil, pool, nil)
	const wsA, wsB, keyB, model = "ws-6894-a", "ws-6894-b", "key-6894-b", "claude-haiku-5-5"
	for _, ws := range []string{wsA, wsB} {
		if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix, account_type, plan) VALUES ($1, $1, $1, 'personal', 'personal_crew')`, ws); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreditLXC(ctx, ws, 100_000_000, "top-up", nil); err != nil {
			t.Fatal(err)
		}
	}
	b, err := s.CreateAgent(ctx, wsB, "Other", "user-b")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AttachAgentKey(ctx, wsB, b.ID, keyB); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FundAgent(ctx, wsB, b.ID, 50_000_000); err != nil {
		t.Fatal(err)
	}
	actx, err := s.takeIncludedAnswer(ctx, wsA, keyB, "atr-6894-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := includedAnswerFrom(actx); !ok {
		t.Fatal("the Crew account took no included answer, with all 200 left")
	}
	actx = WithAgentRequest(actx, AgentRequest{Model: model, Provider: "anthropic"})
	if err := s.ReserveLXCForAgent(actx, keyB, wsB, "res-6894-b", 1_000_000, AgentDebitMeta{RequestedModel: model}); err != nil {
		t.Fatal(err)
	}
	var included bool
	var held int64
	if err := pool.QueryRow(ctx, `SELECT included, held_ulxc FROM lxc_reservations WHERE reservation_id = 'res-6894-b'`).Scan(&included, &held); err != nil {
		t.Fatal(err)
	}
	var claimed *string
	if err := pool.QueryRow(ctx, `SELECT reservation_id FROM plan_allowance_uses WHERE allowance = 'answer' AND ref = 'atr-6894-a'`).Scan(&claimed); err != nil {
		t.Fatal(err)
	}
	if included || held <= 0 || claimed != nil {
		t.Fatalf("account B's hold under account A's answer: included %v, held %d µLXC, A's answer claimed by %v; want a paid hold and A's answer unclaimed",
			included, held, claimed)
	}
	var bal int64
	if err := pool.QueryRow(ctx, `SELECT balance_ulxc FROM agent_account_balances WHERE workspace_id = $1 AND account = $2`,
		wsB, agentAccount(b.ID)).Scan(&bal); err != nil || bal >= 50_000_000 {
		t.Fatalf("account B's agent holds %d µLXC after its hold (%v), want less than its 50 LXC", bal, err)
	}
}
