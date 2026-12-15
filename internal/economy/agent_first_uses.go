package economy

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// agent_first_uses.go — B28.336: THE FIRST USE OF A NEW MODEL, PROVIDER, PAYEE OR MERCHANT WAITS FOR THE OWNER.
//
// Every movement an agent's rules let through records what it used (migration agent_first_uses): the provider and the
// model a request asked, or the payee or merchant a payment paid — whether or not the rule is on, so an owner who turns
// it on at noon is not asked about the morning's. With ApproveFirstUse on, a movement that uses one the agent has never
// used files an approval naming it, whatever its amount, and posts nothing until the owner approves; the approved one
// goes through once and is then recorded, so the next use is no first. A pull within a mandate the owner signed in
// advance is not held. A request that moves nothing (BYOK) neither asks nor records.

// FirstUse is what an approval asks about when it asks for a first use (B28.336): What is model, provider, payee or
// merchant, and Name is the one the agent had never used.
type FirstUse struct {
	What string `json:"what"`
	Name string `json:"name"`
}

// firstUseRules are the rule an approval for each kind of first use is filed under.
var firstUseRules = map[string]string{"model": ProofRuleFirstModel, "provider": ProofRuleFirstProvider,
	"payee": ProofRuleFirstPayee, "merchant": ProofRuleFirstMerchant}

// firstUseOf is what an approval filed under rule asks about, nil for any other rule.
func firstUseOf(rule, model, provider string, p Payee) *FirstUse {
	switch rule {
	case ProofRuleFirstModel:
		return &FirstUse{What: "model", Name: model}
	case ProofRuleFirstProvider:
		return &FirstUse{What: "provider", Name: provider}
	case ProofRuleFirstPayee, ProofRuleFirstMerchant:
		what := "payee"
		if rule == ProofRuleFirstMerchant {
			what = "merchant"
		}
		name := p.Name
		if name == "" {
			name = p.ID
		}
		return &FirstUse{What: what, Name: name}
	}
	return nil
}

// usesOf are what req uses, as they are recorded: the provider then the model of a request, the payee or merchant of
// a payment. Models are known by modelCapKey, so a dated snapshot of a model the agent has used is no first use.
func usesOf(req AgentRequest) []FirstUse {
	if req.Payment {
		switch {
		case req.Payee.ID == "":
			return nil
		case req.Payee.Kind == "merchant":
			return []FirstUse{{What: "merchant", Name: req.Payee.ID}}
		}
		return []FirstUse{{What: "payee", Name: req.Payee.ID}}
	}
	var out []FirstUse
	if req.Provider != "" {
		out = append(out, FirstUse{What: "provider", Name: req.Provider})
	}
	if m := modelCapKey(req.Model); m != "" {
		out = append(out, FirstUse{What: "model", Name: m})
	}
	return out
}

// newUse is the first of req's uses the agent has never used, and false when it has used them all.
func newUse(ctx context.Context, tx pgx.Tx, agentID string, req AgentRequest) (FirstUse, bool, error) {
	for _, u := range usesOf(req) {
		var used bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_first_uses WHERE agent_id = $1 AND kind = $2 AND name = $3)`,
			agentID, u.What, u.Name).Scan(&used); err != nil {
			return u, false, fmt.Errorf("economy: agent's first uses: %w", err)
		}
		if !used {
			return u, true, nil
		}
	}
	return FirstUse{}, false, nil
}

// recordUses records what a movement of amount µLXC the rules let through used, in its transaction; ref is the
// movement. A movement of nothing records nothing.
func recordUses(ctx context.Context, tx pgx.Tx, workspaceID, agentID string, req AgentRequest, amount int64, ref string) error {
	if amount <= 0 {
		return nil
	}
	for _, u := range usesOf(req) {
		if _, err := tx.Exec(ctx, `INSERT INTO agent_first_uses (workspace_id, agent_id, kind, name, ref) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (agent_id, kind, name) DO NOTHING`, workspaceID, agentID, u.What, u.Name, ref); err != nil {
			return fmt.Errorf("economy: record agent's first use: %w", err)
		}
	}
	return nil
}
