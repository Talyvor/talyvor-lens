package economy

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// B28.336 — with "ask before a first use" on, the first request to a provider or a model the agent has never used, and
// the first payment to a payee it has never paid, file an approval naming it and post nothing; approved, the retry
// posts, and the next use asks nobody. With the rule off, a new payee is paid at once.
func TestB28336_AFirstUseWritesNoPostingUntilApproved_TheNextUseAsksNobody(t *testing.T) {
	pool := supplyPool(t)
	ctx := context.Background()
	s := NewDualTokenStore(nil, pool, nil)
	const ws, key = "ws-first-use", "key-first-use"
	sandboxConfirmed(t, pool, ws)
	if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix) VALUES ($1, $1, $1)`, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreditLXC(ctx, ws, 100_000_000, "top-up", nil); err != nil {
		t.Fatal(err)
	}
	agent, err := s.CreateAgent(ctx, ws, "careful", "user-first-use")
	if err != nil {
		t.Fatal(err)
	}
	supplier, err := s.CreateAgent(ctx, ws, "supplier", "user-first-use")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateAgent(ctx, ws, "other supplier", "user-first-use")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AttachAgentKey(ctx, ws, agent.ID, key); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FundAgent(ctx, ws, agent.ID, 50_000_000); err != nil {
		t.Fatal(err)
	}
	firstUse := func(on bool) {
		t.Helper()
		r, err := s.SetAgentRules(ctx, ws, agent.ID, AgentRules{ApproveFirstUse: &on})
		if err != nil {
			t.Fatal(err)
		}
		if *r.ApproveFirstUse != on {
			t.Fatalf("saved approve_first_use = %v, want %v", *r.ApproveFirstUse, on)
		}
	}
	postings := func(account, kind string) (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_postings WHERE workspace_id = $1 AND account = $2 AND kind = $3`,
			ws, account, kind).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	hold := func(model, fingerprint, ref string) error {
		return s.ReserveLXCForAgent(WithAgentRequest(ctx, AgentRequest{Model: model, Provider: "anthropic", Fingerprint: fingerprint}),
			key, ws, ref, 1_000_000, AgentDebitMeta{RequestedModel: model})
	}
	// asked is the approval a refusal filed, which must ask about what for name, and posts nothing.
	asked := func(err error, what, name string) string {
		t.Helper()
		var need *ApprovalNeededError
		if !errors.As(err, &need) || !strings.Contains(err.Error(), "first use of the "+what) {
			t.Fatalf("a first use of the %s %s = %v, want held for approval", what, name, err)
		}
		a, err := s.GetAgentApproval(ctx, ws, need.ApprovalID)
		if err != nil || a.Status != "pending" || a.FirstUse == nil || *a.FirstUse != (FirstUse{What: what, Name: name}) {
			t.Fatalf("the approval = %+v (%v), want pending, asking about the %s %s", a, err, what, name)
		}
		return need.ApprovalID
	}
	approve := func(id string) {
		t.Helper()
		if _, err := s.DecideAgentApproval(ctx, ws, id, true); err != nil {
			t.Fatal(err)
		}
	}
	firstUse(true)

	// A model request to a provider the agent has never used: held, and no hold reaches the agent's ledger.
	id := asked(hold("claude-opus-4-1", "fp-opus-1", "res-opus-1"), "provider", "anthropic")
	if n := postings(agentAccount(agent.ID), "hold"); n != 0 {
		t.Fatalf("a first use held for approval wrote %d hold postings, want none", n)
	}
	approve(id)
	// The approval was for Anthropic: the same request sent to another provider does not use it, and posts nothing.
	err = s.ReserveLXCForAgent(WithAgentRequest(ctx, AgentRequest{Model: "claude-opus-4-1", Provider: "bedrock", Fingerprint: "fp-opus-1"}),
		key, ws, "res-opus-1", 1_000_000, AgentDebitMeta{RequestedModel: "claude-opus-4-1"})
	if !errors.Is(err, ErrAgentRule) || postings(agentAccount(agent.ID), "hold") != 0 {
		t.Fatalf("the approved first use sent to another provider = %v, want refused with no hold", err)
	}
	if err := hold("claude-opus-4-1", "fp-opus-1", "res-opus-1"); err != nil {
		t.Fatalf("the approved first use, retried = %v, want held", err)
	}
	if n := postings(agentAccount(agent.ID), "hold"); n != 1 {
		t.Fatalf("the approved first use wrote %d hold postings, want 1", n)
	}
	// Another question to the same model, by a dated snapshot of its name: no first use, no approval.
	if err := hold("claude-opus-4-1-20250805", "fp-opus-2", "res-opus-2"); err != nil {
		t.Fatalf("a second use of the model = %v, want held without approval", err)
	}
	// A new model from the same provider asks about the model.
	asked(hold("claude-haiku-4-5", "fp-haiku-1", "res-haiku-1"), "model", "claude-haiku-4-5")
	if n := postings(agentAccount(agent.ID), "hold"); n != 2 {
		t.Fatalf("hold postings after a new model was asked about = %d, want 2", n)
	}

	// A payment to a payee the agent has never paid: held, and nothing reaches the payee's ledger.
	_, err = s.PayAgent(ctx, ws, agent.ID, supplier.ID, 2_000_000, "first order")
	id = asked(err, "payee", "supplier")
	if n := postings(agentAccount(supplier.ID), "pay"); n != 0 {
		t.Fatalf("a first payment held for approval posted %d pay rows to the payee, want none", n)
	}
	approve(id)
	if _, err := s.PayAgent(ctx, ws, agent.ID, supplier.ID, 2_000_000, "first order"); err != nil {
		t.Fatalf("the approved first payment, retried = %v, want paid", err)
	}
	if _, err := s.PayAgent(ctx, ws, agent.ID, supplier.ID, 3_000_000, "second order"); err != nil {
		t.Fatalf("a second payment to the payee = %v, want paid without approval", err)
	}
	if n := postings(agentAccount(supplier.ID), "pay"); n != 2 {
		t.Fatalf("the payee's pay rows = %d, want 2", n)
	}

	// With the rule off, a payee the agent has never paid is paid at once.
	firstUse(false)
	if _, err := s.PayAgent(ctx, ws, agent.ID, other.ID, 1_000_000, "unasked"); err != nil {
		t.Fatalf("a first payment with the rule off = %v, want paid", err)
	}
}

// B28.336 — the first-use rule asks the owner, so turning it off loosens the rules (and needs the owner's signature);
// turning it on does not.
func TestB28336_TurningFirstUseOffLoosens_TurningItOnDoesNot(t *testing.T) {
	on, off := true, false
	looser := func(was, now AgentRules) bool {
		for _, c := range rulesChanges(was, now) {
			if c.looser {
				return true
			}
		}
		return false
	}
	if looser(AgentRules{ApproveFirstUse: &on}, AgentRules{ApproveFirstUse: &off}) != true {
		t.Error("turning first use off: looser = false, want true")
	}
	if looser(AgentRules{ApproveFirstUse: &off}, AgentRules{ApproveFirstUse: &on}) != false {
		t.Error("turning first use on: looser = true, want false")
	}
}
