package economy

import (
	"context"
	"errors"
	"testing"
)

// B30.149 — an agent sending credits to an agent whose account is held for review is told only that the account
// cannot be paid just now (ErrPayeeCannotBePaid), never the review sentence about its own account; nothing moves,
// and the sender is not held. The payee side keeps B30.8's any-class rule: a GREEN transfer to the same owner's held
// workspace is refused the same way. A held sender is still told its own account is under review.
func TestB30149_ATransferToAHeldAccountsAgentTellsTheSenderNothingOfTheReview(t *testing.T) {
	pool := supplyPool(t)
	ctx := context.Background()
	s := NewDualTokenStore(nil, pool, nil)
	s.SetOwnerVerifier(earnVerified{})
	const lxc = int64(1_000_000)
	const company, person, companyToo = "ws-acme", "ws-bea", "ws-acme-2"
	for _, ws := range []string{company, person, companyToo} {
		if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix, earn_verified) VALUES ($1, $1, $1, true)`, ws); err != nil {
			t.Fatal(err)
		}
		sandboxConfirmed(t, pool, ws)
	}
	agent := func(ws, name, owner, funding string, credits int64) Agent {
		t.Helper()
		a, err := s.CreateAgent(ctx, ws, name, owner)
		if err != nil {
			t.Fatal(err)
		}
		if credits > 0 {
			if _, err := s.CreditLXC(ctx, ws, credits, "stripe top-up", map[string]interface{}{"funding": funding}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.FundAgent(ctx, ws, a.ID, credits); err != nil {
				t.Fatal(err)
			}
		}
		return a
	}
	buyer := agent(company, "buyer", "user-acme", FundingTest, 100*lxc)
	bea := agent(person, "bea's agent", "user-bea", "", 0)
	own := agent(companyToo, "acme's other agent", "user-acme", FundingLive, 10*lxc)
	if _, err := s.SetAgentHandle(ctx, person, bea.ID, "bea"); err != nil {
		t.Fatal(err)
	}
	hold := func(ws string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO compliance_cases (id, workspace_id, kind, subject_kind, subject_id, name, outcome, status)
			VALUES ($1, $2, 'screening', 'account', $2, 'x', 'hit', 'held')`, "case-review-"+ws, ws); err != nil {
			t.Fatal(err)
		}
	}
	hold(person)
	hold(companyToo)

	for _, to := range []string{"@bea", own.ID} {
		_, err := s.SendCredits(ctx, company, buyer.ID, to, 5*lxc, "")
		if !errors.Is(err, ErrPayeeCannotBePaid) || errors.Is(err, ErrAccountUnderReview) || err.Error() == AccountReviewSentence {
			t.Errorf("a transfer to %s, whose account is held = %v; want only that it cannot be paid just now", to, err)
		}
	}
	var transfers, postings int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM agent_transfers), (SELECT count(*) FROM agent_postings WHERE kind = 'transfer')`).
		Scan(&transfers, &postings); err != nil || transfers != 0 || postings != 0 {
		t.Fatalf("%d transfers, %d postings, %v; a transfer to a held account moves nothing", transfers, postings, err)
	}
	if b, err := s.AgentBook(ctx, company); err != nil || b.Agents[0].BalanceULXC != 100*lxc {
		t.Fatalf("the sender's agent after the refusal = %+v, %v; want its 100 LXC", b.Agents, err)
	}
	if held, err := s.AccountUnderReview(ctx, company); err != nil || held {
		t.Fatalf("the sender under review = %v, %v; sending to a held account holds nothing of the sender's", held, err)
	}

	// The held account sending is told of its own review.
	if _, err := s.SendCredits(ctx, companyToo, own.ID, buyer.ID, 1, ""); !errors.Is(err, ErrAccountUnderReview) {
		t.Fatalf("a held account sends = %v; want its own review", err)
	}
}
