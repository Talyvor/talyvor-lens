package economy

import (
	"context"
	"testing"
	"time"

	"github.com/talyvor/lens/internal/plans"
)

// B68.100 — one included answer covers every model call in its reply turn. A Crew account's agent Nova takes one answer
// for a turn of three model calls (two tool steps and the reply): none is debited and no platform fee is charged, each
// call is booked on Talyvor's line with its request id, and the month counts one answer. Another agent's key of the
// same account is paid under it, as any call. A turn whose only call failed gives its answer back. With none left, the
// same three calls are each debited at their price plus Crew's 3%.
func TestB68100_OneIncludedAnswerCoversEveryModelCallInItsTurn(t *testing.T) {
	pool := supplyPool(t)
	ctx := context.Background()
	s := NewDualTokenStore(nil, pool, nil)
	s.SetPlatformFee(func(context.Context, FeeQuerier, string) (int64, error) { return 300, nil })
	const ws, keyNova, keyOther, model = "ws-68100", "key-68100-nova", "key-68100-other", "claude-haiku-5-5"
	if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix, account_type, plan) VALUES ($1, $1, $1, 'personal', $2)`,
		ws, plans.PersonalCrew); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreditLXC(ctx, ws, 100_000_000, "top-up", nil); err != nil {
		t.Fatal(err)
	}
	agentOf := func(name, key string) string {
		t.Helper()
		a, err := s.CreateAgent(ctx, ws, name, "user-owner")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.AttachAgentKey(ctx, ws, a.ID, key); err != nil {
			t.Fatal(err)
		}
		if _, err := s.FundAgent(ctx, ws, a.ID, 20_000_000); err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	nova, other := agentOf("Nova", keyNova), agentOf("Other", keyOther)
	balance := func(agentID string) int64 {
		t.Helper()
		var b int64
		if err := pool.QueryRow(ctx, `SELECT balance_ulxc FROM agent_account_balances WHERE workspace_id = $1 AND account = $2`,
			ws, agentAccount(agentID)).Scan(&b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	used := func() int64 {
		t.Helper()
		_, n, err := AnswersThisMonth(ctx, pool, ws, plans.PersonalCrew, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	call := func(actx context.Context, key, id string, served bool) {
		t.Helper()
		actx = WithAgentRequest(actx, AgentRequest{Model: model, Provider: "anthropic"})
		if err := s.ReserveLXCForAgent(actx, key, ws, "res-"+id, 50_000, AgentDebitMeta{RequestedModel: model, RequestID: id}); err != nil {
			t.Fatal(err)
		}
		if !served {
			if err := s.ReleaseLXCReservation(ctx, "res-"+id, "the model failed"); err != nil {
				t.Fatal(err)
			}
			return
		}
		if _, _, err := s.SettleLXCReservation(ctx, "res-"+id, 12_000, AgentDebitMeta{ServedModel: model}); err != nil {
			t.Fatal(err)
		}
	}
	turn := func(ref string, calls ...string) {
		t.Helper()
		actx, err := s.takeIncludedAnswer(ctx, ws, keyNova, ref)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range calls {
			call(actx, keyNova, id, true)
		}
		if err := s.keepIncludedAnswer(ctx, ref); err != nil {
			t.Fatal(err)
		}
	}

	// A turn of three model calls on one included answer: nothing debited, three calls on Talyvor's line, one answer.
	before := balance(nova)
	turn("acg-68100-a", "acg-68100-a", "acg-68100-a2", "acg-68100-a3")
	if got := before - balance(nova); got != 0 {
		t.Fatalf("the turn of three calls on an included answer debited Nova %d µLXC; want 0", got)
	}
	var fees int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM lxc_ledger WHERE workspace_id = $1 AND type = 'platform_fee'`, ws).Scan(&fees); err != nil || fees != 0 {
		t.Fatalf("%d platform fee rows (%v) after the included turn; want none", fees, err)
	}
	rows, err := pool.Query(ctx, `SELECT request_id, talyvor_cost_ulxc FROM included_answer_calls
		WHERE workspace_id = $1 AND answer_ref = 'acg-68100-a' ORDER BY created_at, request_id`, ws)
	if err != nil {
		t.Fatal(err)
	}
	var booked []string
	for rows.Next() {
		var id string
		var cost int64
		if err := rows.Scan(&id, &cost); err != nil {
			t.Fatal(err)
		}
		if cost != 12_000 {
			t.Fatalf("Talyvor's line books %d µLXC for %s; want the model's 12000", cost, id)
		}
		booked = append(booked, id)
	}
	if rows.Err() != nil || len(booked) != 3 {
		t.Fatalf("Talyvor's line for the turn = %v (%v); want its three calls by request id", booked, rows.Err())
	}
	var total int64
	if err := pool.QueryRow(ctx, `SELECT talyvor_cost_ulxc FROM plan_allowance_uses WHERE allowance = 'answer' AND ref = 'acg-68100-a'`).Scan(&total); err != nil || total != 36_000 {
		t.Fatalf("the answer's cost to Talyvor = %d (%v); want its three calls' 36000", total, err)
	}
	if n := used(); n != 1 {
		t.Fatalf("answers used = %d after one turn of three calls; want 1", n)
	}

	// Another agent's key of the same account is paid under Nova's answer, as any call.
	actx, err := s.takeIncludedAnswer(ctx, ws, keyNova, "acg-68100-b")
	if err != nil {
		t.Fatal(err)
	}
	otherBefore := balance(other)
	call(actx, keyOther, "acg-68100-b", true)
	if got := otherBefore - balance(other); got != 12_000+PlatformFee(12_000, 300) {
		t.Fatalf("another agent's call under Nova's answer debited it %d µLXC; want its price and fee", got)
	}
	if err := s.keepIncludedAnswer(ctx, "acg-68100-b"); err != nil {
		t.Fatal(err)
	}
	if n := used(); n != 1 {
		t.Fatalf("answers used = %d after another agent's call under Nova's answer; want 1, the unused answer given back", n)
	}

	// A turn whose call failed gives its answer back, and debits nothing.
	before = balance(nova)
	actx, err = s.takeIncludedAnswer(ctx, ws, keyNova, "acg-68100-c")
	if err != nil {
		t.Fatal(err)
	}
	call(actx, keyNova, "acg-68100-c", false)
	if err := s.keepIncludedAnswer(ctx, "acg-68100-c"); err != nil {
		t.Fatal(err)
	}
	if n, got := used(), before-balance(nova); n != 1 || got != 0 {
		t.Fatalf("after a failed turn: answers used %d, Nova debited %d µLXC; want 1 and 0", n, got)
	}

	// With none left, the same turn's three calls are each paid.
	if _, err := pool.Exec(ctx, `INSERT INTO plan_allowance_uses (workspace_id, allowance, ref, currency, amount, month)
		VALUES ($1, 'answer', 'used-up', 'LXC', 100000, date_trunc('month', now() AT TIME ZONE 'UTC')::date)`, ws); err != nil {
		t.Fatal(err)
	}
	before = balance(nova)
	turn("acg-68100-d", "acg-68100-d", "acg-68100-d2", "acg-68100-d3")
	if got, want := before-balance(nova), 3*(12_000+PlatformFee(12_000, 300)); got != want {
		t.Fatalf("with no answer left the turn of three calls debited Nova %d µLXC; want %d", got, want)
	}
}
