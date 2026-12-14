package economy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/plans"
)

// plan_answers.go — B68.94: EACH PLAN INCLUDES AGENT ANSWERS A MONTH (Nick, 13 Dec 2026: "include").
//
// A reply turn — an agent answering in its own thread (B68.3) or in a chat (B68.76, B68.87), and nothing else: not a
// scheduled prompt, not the agent's own API calls — first takes one of its account's included answers this calendar
// month (UTC), plans.AnswersIncluded, under a lock on the account's answers as B61.58 takes a free conversion. The turn
// is then asked as the agent's key as always, so its rules judge it (a paused agent answers nothing) and its pace still
// applies; but its hold moves no money — the agent's balance is not held or debited, no platform fee is charged, and
// nothing counts toward its spend limits — and its settle books what the model cost on Talyvor's line: the answer's own
// plan_allowance_uses row (talyvor_cost_ulxc), with the turn's request id as its ref. A turn that fails or is refused
// gives its answer back (releaseAllowance). With none left, the turn is asked and paid exactly as before.
//
// Only one hold per answer is included: the first the turn's call takes claims the answer's row. A call whose hold is
// not included — reservations off, a model call served without a hold — is paid by the agent as before, and the
// answer is given back.

// AllowanceAnswer is the included agent answers a month.
const AllowanceAnswer = "answer"

// currencyAnswer is the currency an answer's row is kept in: one answer, its cost in µLXC.
const currencyAnswer = "LXC"

type includedAnswerKey struct{}

// includedAnswer is the answer a reply turn took: its account, and the turn's request id, the answer's ref.
type includedAnswer struct{ workspaceID, ref string }

func includedAnswerFrom(ctx context.Context) (includedAnswer, bool) {
	a, ok := ctx.Value(includedAnswerKey{}).(includedAnswer)
	return a, ok
}

// takeIncludedAnswer takes one of workspaceID's included answers this month for the reply turn ref, if one is left, and
// answers ctx carrying it to the turn's hold; with none left, ctx as it was.
func (s *DualTokenStore) takeIncludedAnswer(ctx context.Context, workspaceID, ref string) (context.Context, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ctx, fmt.Errorf("economy: an included answer: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockAllowance(ctx, tx, workspaceID, AllowanceAnswer); err != nil {
		return ctx, err
	}
	plan, err := plans.PlanOf(ctx, tx, workspaceID)
	if err != nil {
		return ctx, err
	}
	now := time.Now()
	used, err := allowanceUsed(ctx, tx, workspaceID, AllowanceAnswer, "", now)
	if err != nil {
		return ctx, err
	}
	if allowanceLeft(plans.AnswersIncluded(plan), used) == 0 {
		return ctx, nil
	}
	if err := useAllowance(ctx, tx, workspaceID, AllowanceAnswer, ref, currencyAnswer, 1, now); err != nil {
		return ctx, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ctx, fmt.Errorf("economy: an included answer: %w", err)
	}
	return context.WithValue(ctx, includedAnswerKey{}, includedAnswer{workspaceID: workspaceID, ref: ref}), nil
}

// keepIncludedAnswer ends the reply turn ref's included answer, if it took one: given back when no call was held on it —
// the turn failed before its call, its rules refused it, or the agent paid for it. A hold on it that was released (the
// call failed) gave it back already; one that settled keeps it, whatever the turn made of the answer, since the model
// was paid for.
func (s *DualTokenStore) keepIncludedAnswer(ctx context.Context, ref string) error {
	_, err := s.pool.Exec(ctx, `UPDATE plan_allowance_uses SET released_at = now()
		WHERE allowance = $1 AND ref = $2 AND released_at IS NULL AND reservation_id IS NULL`, AllowanceAnswer, ref)
	if err != nil {
		return fmt.Errorf("economy: an included answer: %w", err)
	}
	return nil
}

// holdIncludedAnswer takes, in tx, the hold reservationID of scopedKeyID's call as the included answer ctx carries, and
// answers whether it did. It does when the key is an agent's of workspaceID, the answer is workspaceID's and still
// unclaimed: the agent's rules judge the call, and the hold, of nothing, is kept with bound heldLXC, the most Talyvor
// pays for it. Otherwise nothing is written, and the call is held and paid as any other.
func (s *DualTokenStore) holdIncludedAnswer(ctx context.Context, tx pgx.Tx, scopedKeyID, workspaceID, reservationID string, heldLXC int64, meta AgentDebitMeta) (bool, error) {
	a, ok := includedAnswerFrom(ctx)
	if !ok || a.workspaceID != workspaceID {
		return false, nil
	}
	var agentID string
	err := tx.QueryRow(ctx, `SELECT a.id FROM agent_account_keys k JOIN agent_accounts a ON a.id = k.agent_id
		WHERE k.scoped_key_id = $1 AND a.workspace_id = $2`, scopedKeyID, workspaceID).Scan(&agentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("economy: agent of key: %w", err)
	}
	var replay bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM lxc_reservations WHERE reservation_id = $1)`, reservationID).Scan(&replay); err != nil {
		return false, fmt.Errorf("economy: reservation claim: %w", err)
	}
	if replay {
		return false, nil
	}
	if err := lockAgent(ctx, tx, workspaceID, agentID); err != nil {
		return false, err
	}
	if err := judgeIncludedAnswer(ctx, tx, workspaceID, agentID); err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `UPDATE plan_allowance_uses SET reservation_id = $1, bound_ulxc = $2
		WHERE allowance = $3 AND ref = $4 AND workspace_id = $5 AND released_at IS NULL AND reservation_id IS NULL`,
		reservationID, heldLXC, AllowanceAnswer, a.ref, workspaceID)
	if err != nil {
		return false, fmt.Errorf("economy: an included answer: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO lxc_reservations (reservation_id, scoped_key_id, workspace_id, held_ulxc, status, requested_model, request_id, platform_fee_bps, included)
		VALUES ($1, $2, $3, 0, 'held', $4, $5, 0, true)`,
		reservationID, scopedKeyID, workspaceID, nullIfEmpty(meta.RequestedModel), nullIfEmpty(meta.RequestID)); err != nil {
		return false, fmt.Errorf("economy: reservation claim: %w", err)
	}
	return true, nil
}

// judgeIncludedAnswer is the agent's rules on an included answer's call: everything they say of a model request but
// its amount — paused, the hours it may work, the models and providers it may use, and its pace. Its spend limits do
// not judge it, since it spends nothing.
func judgeIncludedAnswer(ctx context.Context, tx pgx.Tx, workspaceID, agentID string) error {
	if err := refuseIfPaused(ctx, tx, agentID); err != nil {
		return err
	}
	req := agentRequestFrom(ctx)
	r, err := agentRulesInForce(ctx, tx, agentID, req.At)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("economy: agent rules: %w", err)
	}
	loc, err := r.location()
	if err != nil {
		return ruleRefusal("the agent's timezone %q cannot be read", r.Timezone)
	}
	if r.ActiveFrom != "" && !inWindow(req.At.In(loc), r.ActiveFrom, r.ActiveUntil) {
		return ruleRefusal("the agent may spend only between %s and %s (%s)", r.ActiveFrom, r.ActiveUntil, r.Timezone)
	}
	if len(r.AllowedModels) > 0 && !slices.Contains(r.AllowedModels, req.Model) {
		return ruleRefusal("the agent may not use the model %q", req.Model)
	}
	if len(r.AllowedProviders) > 0 && !slices.Contains(r.AllowedProviders, req.Provider) {
		return ruleRefusal("the agent may not use the provider %q", req.Provider)
	}
	if rpm := limitOf(r.RequestsPerMinute); rpm > 0 {
		asked, err := agentRequestsSince(ctx, tx, workspaceID, agentID, req.At.Add(-time.Minute))
		if err != nil {
			return fmt.Errorf("economy: agent requests so far: %w", err)
		}
		if asked >= rpm {
			return fmt.Errorf("%w: the agent may make %d requests a minute and has made %d in the last minute; try again shortly",
				ErrAgentRequestRate, rpm, asked)
		}
	}
	return nil
}

// settleIncludedAnswer settles, in tx, the included answer's hold reservationID at the model's price finalLXC: what it
// cost, up to its bound, is booked on Talyvor's line, and nothing is charged. cut reports a clamp to the bound.
func settleIncludedAnswer(ctx context.Context, tx pgx.Tx, reservationID string, finalLXC int64, cut *holdCut, model string) error {
	var bound int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(bound_ulxc, 0) FROM plan_allowance_uses WHERE reservation_id = $1`,
		reservationID).Scan(&bound); err != nil {
		return fmt.Errorf("economy: an included answer's settle: %w", err)
	}
	if finalLXC > bound {
		*cut = holdCut{model: model, delivered: finalLXC, held: bound, writtenOff: finalLXC - bound}
		finalLXC = bound
	}
	if _, err := tx.Exec(ctx, `UPDATE plan_allowance_uses SET talyvor_cost_ulxc = $2 WHERE reservation_id = $1`,
		reservationID, finalLXC); err != nil {
		return fmt.Errorf("economy: an included answer's settle: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE lxc_reservations SET status = 'settled', settled_ulxc = 0, resolved_at = now() WHERE reservation_id = $1`,
		reservationID); err != nil {
		return fmt.Errorf("economy: mark settled: %w", err)
	}
	return nil
}

// releaseIncludedAnswer releases, in tx, the included answer's hold reservationID: nothing was held, so nothing moves,
// and the answer is given back.
func releaseIncludedAnswer(ctx context.Context, tx pgx.Tx, reservationID string) error {
	if _, err := tx.Exec(ctx, `UPDATE plan_allowance_uses SET released_at = now() WHERE reservation_id = $1 AND released_at IS NULL`,
		reservationID); err != nil {
		return fmt.Errorf("economy: an included answer's release: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE lxc_reservations SET status = 'released', settled_ulxc = 0, resolved_at = now() WHERE reservation_id = $1`,
		reservationID); err != nil {
		return fmt.Errorf("economy: mark released: %w", err)
	}
	return nil
}

// AnswersThisMonth is how many agent answers workspaceID's plan includes in the month of at (-1 for no limit) and how
// many of them it has used, for its Plan page.
func AnswersThisMonth(ctx context.Context, q FeeQuerier, workspaceID, plan string, at time.Time) (included, used int64, err error) {
	used, err = allowanceUsed(ctx, q, workspaceID, AllowanceAnswer, "", at)
	return plans.AnswersIncluded(plan), used, err
}
