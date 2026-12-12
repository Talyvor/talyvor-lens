package economy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/talyvor/lens/internal/passkey"
)

// agent_rules_proposals.go — B52.41: A RAISE FILED FOR THE PASSKEY.
//
// A connected assistant cannot sign with the owner's passkey, so a change it asks for that loosens an agent's rules is
// kept as a proposal and applies nothing. The owner opens it, signs its challenge (the same one PUT …/rules would ask
// for, B55.13) and approves it once. A proposal that only tightens applies at once, as PUT …/rules does unsigned.
//
// B28.319: an agent asks for a higher daily limit itself, through MCP (agent_request_limit). Its request is a proposal
// filed by the agent naming only the daily limit and why; it applies nothing. Approved, it raises the daily limit of the
// rules in force at that moment, signed as any raise is, and nothing else; a person may decline it instead.

// ErrLimitRequestWaiting: the agent already has a request for a higher limit waiting for a person.
var ErrLimitRequestWaiting = errors.New("a request of yours for a higher daily limit is already waiting for a person")

// ErrRulesProposalNotFound: no such pending proposal for this agent.
var ErrRulesProposalNotFound = errors.New("economy: no such rules proposal waiting for this agent")

// FiledRules is a proposal as filed: pending with its id when it loosens the rules, applied when it does not.
type FiledRules struct {
	ID      string     `json:"id,omitempty"`
	Status  string     `json:"status"` // pending | applied | declined
	Changes []string   `json:"changes"`
	Rules   AgentRules `json:"rules"`
	// B28.319: who filed it — owner (a connected assistant on the owner's token) or the agent itself — and, for an
	// agent's request, the daily limit it asks for in the rules' currency and why.
	AgentID         string     `json:"agent_id,omitempty"`
	FiledBy         string     `json:"filed_by,omitempty"`
	DailyLimitMinor int64      `json:"daily_limit_minor,omitempty"`
	Currency        string     `json:"currency,omitempty"`
	Reason          string     `json:"reason,omitempty"`
	CreatedAt       *time.Time `json:"created_at,omitempty"`
}

// ProposeAgentRules files rules for the agent: kept as a pending proposal when they loosen any rule in force, applied
// at once (recorded with who ctx names, WithRulesChange) when they do not.
func (s *DualTokenStore) ProposeAgentRules(ctx context.Context, workspaceID, agentID string, rules AgentRules) (FiledRules, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return FiledRules{}, fmt.Errorf("economy: propose agent rules: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	now, j, _, err := s.proposeRulesTx(ctx, tx, workspaceID, agentID, RulesProposal{Rules: &rules})
	if err != nil {
		return FiledRules{}, err
	}
	if !j.Looser {
		return FiledRules{Status: "applied", Changes: j.Changes, Rules: now}, tx.Commit(ctx)
	}
	_ = tx.Rollback(ctx)
	b, err := json.Marshal(rules)
	if err != nil {
		return FiledRules{}, err
	}
	f := FiledRules{ID: "rprop_" + uuid.NewString(), Status: "pending", Changes: j.Changes, Rules: rules}
	if _, err := s.pool.Exec(ctx, `INSERT INTO agent_rules_proposals (id, workspace_id, agent_id, rules) VALUES ($1, $2, $3, $4::jsonb)`,
		f.ID, workspaceID, agentID, string(b)); err != nil { // a string, so the simple protocol sends JSON, not bytea
		return FiledRules{}, fmt.Errorf("economy: file rules proposal: %w", err)
	}
	return f, nil
}

// pendingProposal reads a pending proposal's rules, locked inside a transaction so it is approved once. An agent's
// request (B28.319) is the rules in force with its daily limit raised.
func pendingProposal(ctx context.Context, q pgxDB, workspaceID, agentID, proposalID string) (AgentRules, error) {
	var b []byte
	var daily *int64
	err := q.QueryRow(ctx, `SELECT rules, daily_limit_minor FROM agent_rules_proposals WHERE id = $1 AND workspace_id = $2
		AND agent_id = $3 AND status = 'pending' FOR UPDATE`, proposalID, workspaceID, agentID).Scan(&b, &daily)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentRules{}, ErrRulesProposalNotFound
	}
	if err != nil {
		return AgentRules{}, fmt.Errorf("economy: rules proposal: %w", err)
	}
	if daily != nil {
		rules, err := getAgentRules(ctx, q, workspaceID, agentID)
		rules.DailyLimitMinor = *daily
		return rules, err
	}
	var rules AgentRules
	return rules, json.Unmarshal(b, &rules)
}

// RequestAgentDailyLimit files the agent's own request for a daily limit of dailyLimitMinor, in its rules' currency,
// with why: pending until a person approves it, changing nothing until then. It must raise a daily limit the agent has.
func (s *DualTokenStore) RequestAgentDailyLimit(ctx context.Context, workspaceID, agentID string, dailyLimitMinor int64, reason string) (FiledRules, error) {
	reason = strings.TrimSpace(reason)
	switch {
	case reason == "":
		return FiledRules{}, fmt.Errorf("%w: say why you need a higher daily limit, for the person approving it", ErrAgentRule)
	case utf8.RuneCountInString(reason) > 500:
		return FiledRules{}, fmt.Errorf("%w: the reason must be at most 500 characters", ErrAgentRule)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return FiledRules{}, fmt.Errorf("economy: request a daily limit: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rules, err := getAgentRules(ctx, tx, workspaceID, agentID)
	if err != nil {
		return FiledRules{}, err
	}
	switch {
	case rules.DailyLimitMinor <= 0:
		return FiledRules{}, fmt.Errorf("%w: you have no daily limit to raise", ErrAgentRule)
	case dailyLimitMinor <= rules.DailyLimitMinor:
		return FiledRules{}, fmt.Errorf("%w: ask for more than your daily limit of %s", ErrAgentRule, rules.rulesAmount(rules.DailyLimitMinor))
	}
	asked := rules
	asked.DailyLimitMinor = dailyLimitMinor
	_, j, _, err := s.proposeRulesTx(ctx, tx, workspaceID, agentID, RulesProposal{Rules: &asked})
	if err != nil {
		return FiledRules{}, err
	}
	_ = tx.Rollback(ctx) // judged only: nothing changes before a person approves it
	if !j.Looser {
		return FiledRules{}, fmt.Errorf("%w: ask for more than your daily limit of %s", ErrAgentRule, rules.rulesAmount(rules.DailyLimitMinor))
	}
	b, err := json.Marshal(asked)
	if err != nil {
		return FiledRules{}, err
	}
	at := time.Now().UTC()
	f := FiledRules{ID: "rprop_" + uuid.NewString(), Status: "pending", Changes: j.Changes, Rules: asked, AgentID: agentID, FiledBy: "agent",
		DailyLimitMinor: dailyLimitMinor, Currency: rules.currency(), Reason: reason, CreatedAt: &at}
	_, err = s.pool.Exec(ctx, `INSERT INTO agent_rules_proposals (id, workspace_id, agent_id, rules, filed_by, daily_limit_minor, reason, created_at)
		VALUES ($1, $2, $3, $4::jsonb, 'agent', $5, $6, $7)`, f.ID, workspaceID, agentID, string(b), dailyLimitMinor, reason, at)
	if pe := (*pgconn.PgError)(nil); errors.As(err, &pe) && pe.Code == "23505" {
		return FiledRules{}, ErrLimitRequestWaiting
	}
	if err != nil {
		return FiledRules{}, fmt.Errorf("economy: request a daily limit: %w", err)
	}
	return f, nil
}

// RulesProposals lists the workspace's proposals waiting for a person, newest first: one agent's when agentID is set.
func (s *DualTokenStore) RulesProposals(ctx context.Context, workspaceID, agentID string) ([]FiledRules, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, agent_id, rules, filed_by, COALESCE(daily_limit_minor, 0), reason, created_at
		FROM agent_rules_proposals WHERE workspace_id = $1 AND ($2 = '' OR agent_id = $2) AND status = 'pending'
		ORDER BY created_at DESC, id`, workspaceID, agentID)
	if err != nil {
		return nil, fmt.Errorf("economy: rules proposals: %w", err)
	}
	defer rows.Close()
	out := []FiledRules{}
	for rows.Next() {
		f := FiledRules{Status: "pending", Changes: []string{}}
		var b []byte
		var at time.Time
		if err := rows.Scan(&f.ID, &f.AgentID, &b, &f.FiledBy, &f.DailyLimitMinor, &f.Reason, &at); err != nil {
			return nil, fmt.Errorf("economy: rules proposals: %w", err)
		}
		if err := json.Unmarshal(b, &f.Rules); err != nil {
			return nil, err
		}
		f.Currency, f.CreatedAt = f.Rules.currency(), &at
		out = append(out, f)
	}
	return out, rows.Err()
}

// DeclineRulesProposal declines a pending proposal: it never applies.
func (s *DualTokenStore) DeclineRulesProposal(ctx context.Context, workspaceID, agentID, proposalID string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE agent_rules_proposals SET status = 'declined', declined_at = now()
		WHERE id = $1 AND workspace_id = $2 AND agent_id = $3 AND status = 'pending'`, proposalID, workspaceID, agentID)
	if err != nil {
		return fmt.Errorf("economy: decline rules proposal: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrRulesProposalNotFound
	}
	return nil
}

// RulesProposalChallenge is RulesChallenge for a pending proposal's rules, and those rules.
func (s *DualTokenStore) RulesProposalChallenge(ctx context.Context, workspaceID, agentID, proposalID string) (RulesJudgement, AgentRules, error) {
	rules, err := pendingProposal(ctx, s.pool, workspaceID, agentID, proposalID)
	if err != nil {
		return RulesJudgement{}, rules, err
	}
	j, err := s.RulesChallenge(ctx, workspaceID, agentID, RulesProposal{Rules: &rules})
	return j, rules, err
}

// ApproveRulesProposal applies a pending proposal once and returns the rules now in force. When it still loosens them
// and the workspace has a passkey or device key, only with a's assertion over RulesProposalChallenge's challenge,
// spent in the same transaction, as ChangeAgentRules does.
func (s *DualTokenStore) ApproveRulesProposal(ctx context.Context, workspaceID, agentID, proposalID string, a *passkey.Assertion) (AgentRules, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return AgentRules{}, fmt.Errorf("economy: approve rules proposal: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// B28.319: the rules lock before the proposal is read, as an agent's request raises the rules in force now.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('agent_rules:' || $1, 0))`, agentID); err != nil {
		return AgentRules{}, fmt.Errorf("economy: approve rules proposal: %w", err)
	}
	rules, err := pendingProposal(ctx, tx, workspaceID, agentID, proposalID)
	if err != nil {
		return AgentRules{}, err
	}
	now, j, purpose, err := s.proposeRulesTx(ctx, tx, workspaceID, agentID, RulesProposal{Rules: &rules})
	if err != nil {
		return now, err
	}
	if j.Looser {
		if err := s.authorizeLooserTx(ctx, tx, workspaceID, purpose, a, ErrRulesUnsigned); err != nil {
			return now, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_rules_proposals SET status = 'applied', applied_at = now() WHERE id = $1`, proposalID); err != nil {
		return now, fmt.Errorf("economy: approve rules proposal: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return now, fmt.Errorf("economy: approve rules proposal: %w", err)
	}
	return now, nil
}
