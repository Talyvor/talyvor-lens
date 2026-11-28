package proxy

import (
	"context"
	"fmt"
	"testing"
)

// B58.13 — a used-up ceiling stops short prompts too.
//
// lxcEstimate converts bytes to tokens with len(prompt)/4, which floors, so a prompt of 1, 2 or 3 bytes
// was zero tokens, priced at zero on every model, and took both callers' `<= 0` free branch: an agent at
// a fully used ceiling was served "ok?", "go" and "y" with no debit, and a workspace with no credit was
// admitted for them. Nick, 11 Nov 2026: a minimum charge of 1 µLXC on every prompt ("a charge rounds
// up, and blocking would stop agents mid-task"). So a served prompt that prices under 1 µLXC is
// charged 1 µLXC, and at a used-up ceiling it is refused like any other prompt.
//
// The empty prompt is left as it was: an embeddings body derives it at any size, and pricing that is
// its own decision (lxc_estimate_embeddings_test.go).
func TestLXCEstimate_AShortPromptIsChargedTheOneMicroLXCFloor(t *testing.T) {
	for _, model := range []string{"gpt-4o", unknownModel} {
		t.Run(model, func(t *testing.T) {
			for _, p := range []string{"y", "go", "ok?"} {
				if got := lxcEstimate(model, p); got != minPromptChargeULXC {
					t.Errorf("lxcEstimate(%q, %q) = %d µLXC, want the %d µLXC floor", model, p, got, minPromptChargeULXC)
				}
			}
			// The floor never lowers a prompt that already prices above it.
			const long = "four score and seven years ago our fathers brought forth on this continent"
			if got := lxcEstimate(model, long); got <= minPromptChargeULXC {
				t.Errorf("lxcEstimate(%q, %d bytes) = %d µLXC, want more than the floor", model, len(long), got)
			}
			if got := lxcEstimate(model, ""); got != 0 {
				t.Errorf("lxcEstimate(%q, \"\") = %d, want 0 (the empty prompt is not floored)", model, got)
			}
		})
	}
}

// The admission gate: a workspace with no credit is refused a short prompt, as it is a long one.
func TestLXCGateBlocks_AShortPromptIsRefusedOnAZeroBalance(t *testing.T) {
	for _, short := range []string{"ok?", "go", "y"} {
		if !gateProxy(&fakeLXCReader{balance: 0}, true, true).lxcGateBlocks(context.Background(), "wsA", "gpt-4o", short) {
			t.Errorf("a %d-byte prompt was admitted on a zero balance", len(short))
		}
		if gateProxy(&fakeLXCReader{balance: minPromptChargeULXC}, true, true).lxcGateBlocks(context.Background(), "wsA", "gpt-4o", short) {
			t.Errorf("a %d-byte prompt was refused on a balance of %d µLXC, which covers the floor", len(short), minPromptChargeULXC)
		}
	}
}

// Through real Postgres and the real ceiling: an agent whose sub-budget is fully used is refused "ok?",
// "go" and "y" and nothing is booked; an agent with room left is charged exactly the 1 µLXC floor, on its
// claim row, its sub-budget and the workspace ledger.
func TestRealPG_AnExhaustedAgentCeilingRefusesASubFourBytePrompt(t *testing.T) {
	p, _, pool := agentAllocHarness(t)
	ctx := context.Background()
	const key = "agent-short-prompt-floor"
	const ws = "ws-short-prompt-floor"

	if _, err := pool.Exec(ctx,
		`INSERT INTO lxc_balances (workspace_id, balance) VALUES ($1, 100000000)`, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_lxc_subbudgets (scoped_key_id, workspace_id, ceiling_lxc, spent_lxc)
		 VALUES ($1, $2, 1000, 1000)`, key, ws); err != nil {
		t.Fatal(err)
	}
	claims := func() int {
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM lxc_spend_claims WHERE scoped_key_id = $1`, key).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	for _, short := range []string{"ok?", "go", "y"} {
		if !p.agentAllocationBlocks(ctx, key, ws, agentTestModel, short, fmt.Sprintf("req-short-%d", len(short))) {
			t.Errorf("a %d-byte prompt was served at a used-up ceiling", len(short))
		}
	}
	if n := claims(); n != 0 {
		t.Fatalf("refused prompts booked %d claim row(s)", n)
	}

	// Room for one more µLXC: "ok?" is served and charged the floor.
	if _, err := pool.Exec(ctx,
		`UPDATE agent_lxc_subbudgets SET spent_lxc = 999 WHERE scoped_key_id = $1`, key); err != nil {
		t.Fatal(err)
	}
	if p.agentAllocationBlocks(ctx, key, ws, agentTestModel, "ok?", "req-short-room") {
		t.Fatal("\"ok?\" was refused with 1 µLXC left on the ceiling")
	}
	var claimed int64
	if err := pool.QueryRow(ctx,
		`SELECT lxc_amount FROM lxc_spend_claims WHERE scoped_key_id = $1`, key).Scan(&claimed); err != nil {
		t.Fatal(err)
	}
	if claimed != minPromptChargeULXC {
		t.Errorf("claim row lxc_amount = %d, want %d", claimed, minPromptChargeULXC)
	}
	var spent int64
	if err := pool.QueryRow(ctx,
		`SELECT spent_lxc FROM agent_lxc_subbudgets WHERE scoped_key_id = $1`, key).Scan(&spent); err != nil {
		t.Fatal(err)
	}
	if spent != 1000 {
		t.Errorf("spent_lxc = %d after the floor charge, want 1000", spent)
	}
	var ledger int64
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(sum(amount), 0) FROM lxc_ledger WHERE workspace_id = $1`, ws).Scan(&ledger); err != nil {
		t.Fatal(err)
	}
	if ledger != -minPromptChargeULXC {
		t.Errorf("workspace ledger moved %d µLXC, want %d", ledger, -minPromptChargeULXC)
	}
}
