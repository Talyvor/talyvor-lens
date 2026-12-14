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
// B68.100: one answer covers every model call in its turn — a chat turn's tool steps and its reply (B68.88) — as long as
// each is the same turn's (the answer the context carries), the same workspace's and the same agent key's the answer was
// taken for: each call is held of nothing and booked on Talyvor's line by its own request id (included_answer_calls),
// and the turn still takes one answer from the month's count. At most includedAnswerCalls calls are held on one answer,
// the most a turn makes. A call whose hold is not included — another key's, reservations off, a model call served
// without a hold — is paid by the agent as before. The answer is given back when none of its calls was served: the
// turn failed or was refused before the model answered it.

// AllowanceAnswer is the included agent answers a month.
const AllowanceAnswer = "answer"

// currencyAnswer is the currency an answer's row is kept in: one answer, its cost in µLXC.
const currencyAnswer = "LXC"

// includedAnswerCalls bounds the model calls held on one included answer: a chat turn's tool steps and its reply.
const includedAnswerCalls = chatAgentToolSteps + 1

type includedAnswerKey struct{}

// includedAnswer is the answer a reply turn took: its account, the agent key the turn is asked as, and the turn's request
// id, the answer's ref.
type includedAnswer struct{ workspaceID, scopedKeyID, ref string }

func includedAnswerFrom(ctx context.Context) (includedAnswer, bool) {
	a, ok := ctx.Value(includedAnswerKey{}).(includedAnswer)
	return a, ok
}

// takeIncludedAnswer takes one of workspaceID's included answers this month for the reply turn ref, asked as the agent
// key scopedKeyID, if one is left, and answers ctx carrying it to the turn's holds; with none left, ctx as it was.
func (s *DualTokenStore) takeIncludedAnswer(ctx context.Context, workspaceID, scopedKeyID, ref string) (context.Context, error) {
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
	return context.WithValue(ctx, includedAnswerKey{}, includedAnswer{workspaceID: workspaceID, scopedKeyID: scopedKeyID, ref: ref}), nil
}

// keepIncludedAnswer ends the reply turn ref's included answer, if it took one: given back when none of the turn's calls
// is held or was served on it — the turn failed before its call, its rules refused it, its calls failed, or the agent
// paid for them. One a call on it was served keeps it, whatever the turn made of the answer, since Talyvor paid the
// model.
func (s *DualTokenStore) keepIncludedAnswer(ctx context.Context, ref string) error {
	_, err := s.pool.Exec(ctx, `UPDATE plan_allowance_uses u SET released_at = now()
		WHERE u.allowance = $1 AND u.ref = $2 AND u.released_at IS NULL AND NOT EXISTS (`+includedAnswerServed+`)`, AllowanceAnswer, ref)
	if err != nil {
		return fmt.Errorf("economy: an included answer: %w", err)
	}
	return nil
}

// includedAnswerServed, of the answer row u, is whether any of its calls is held or was served: then it is kept.
const includedAnswerServed = `SELECT 1 FROM included_answer_calls c JOIN lxc_reservations r ON r.reservation_id = c.reservation_id
	WHERE c.answer_ref = u.ref AND r.status IN ('held', 'settled')`

// holdIncludedAnswer takes, in tx, the hold reservationID of scopedKeyID's call as the included answer ctx carries, and
// answers whether it did. It does when the answer is workspaceID's and was taken for scopedKeyID, the key is an agent's
// of workspaceID, and the answer is still held with fewer than includedAnswerCalls calls on it: the agent's rules judge
// the call, and the hold, of nothing, is kept on Talyvor's line with bound heldLXC, the most Talyvor pays for it.
// Otherwise nothing is written, and the call is held and paid as any other.
func (s *DualTokenStore) holdIncludedAnswer(ctx context.Context, tx pgx.Tx, scopedKeyID, workspaceID, reservationID string, heldLXC int64, meta AgentDebitMeta) (bool, error) {
	a, ok := includedAnswerFrom(ctx)
	if !ok || a.workspaceID != workspaceID || a.scopedKeyID != scopedKeyID {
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
	// The answer's row is locked while its calls are counted, so no two holds pass the bound together.
	var calls int
	err = tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM included_answer_calls c WHERE c.answer_ref = u.ref)
		FROM plan_allowance_uses u WHERE u.allowance = $1 AND u.ref = $2 AND u.workspace_id = $3 AND u.released_at IS NULL
		FOR UPDATE`, AllowanceAnswer, a.ref, workspaceID).Scan(&calls)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("economy: an included answer: %w", err)
	}
	if calls >= includedAnswerCalls {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO included_answer_calls (reservation_id, workspace_id, answer_ref, scoped_key_id, request_id, bound_ulxc)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		reservationID, workspaceID, a.ref, scopedKeyID, nullIfEmpty(meta.RequestID), heldLXC); err != nil {
		return false, fmt.Errorf("economy: an included answer: %w", err)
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
// cost, up to its bound, is booked on Talyvor's line — the call's own row, and added to its answer's — and nothing is
// charged. cut reports a clamp to the bound.
func settleIncludedAnswer(ctx context.Context, tx pgx.Tx, reservationID string, finalLXC int64, cut *holdCut, model string) error {
	var bound int64
	var ref string
	if err := tx.QueryRow(ctx, `SELECT bound_ulxc, answer_ref FROM included_answer_calls WHERE reservation_id = $1`,
		reservationID).Scan(&bound, &ref); err != nil {
		return fmt.Errorf("economy: an included answer's settle: %w", err)
	}
	if finalLXC > bound {
		*cut = holdCut{model: model, delivered: finalLXC, held: bound, writtenOff: finalLXC - bound}
		finalLXC = bound
	}
	if _, err := tx.Exec(ctx, `UPDATE included_answer_calls SET talyvor_cost_ulxc = $2 WHERE reservation_id = $1`,
		reservationID, finalLXC); err != nil {
		return fmt.Errorf("economy: an included answer's settle: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE plan_allowance_uses SET talyvor_cost_ulxc = COALESCE(talyvor_cost_ulxc, 0) + $3
		WHERE allowance = $1 AND ref = $2`, AllowanceAnswer, ref, finalLXC); err != nil {
		return fmt.Errorf("economy: an included answer's settle: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE lxc_reservations SET status = 'settled', settled_ulxc = 0, resolved_at = now() WHERE reservation_id = $1`,
		reservationID); err != nil {
		return fmt.Errorf("economy: mark settled: %w", err)
	}
	return nil
}

// releaseIncludedAnswer releases, in tx, the included answer's hold reservationID: nothing was held, so nothing moves,
// and the answer is given back unless another of its calls is held or was served.
func releaseIncludedAnswer(ctx context.Context, tx pgx.Tx, reservationID string) error {
	if _, err := tx.Exec(ctx, `UPDATE lxc_reservations SET status = 'released', settled_ulxc = 0, resolved_at = now() WHERE reservation_id = $1`,
		reservationID); err != nil {
		return fmt.Errorf("economy: mark released: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE plan_allowance_uses u SET released_at = now() FROM included_answer_calls i
		WHERE i.reservation_id = $1 AND u.allowance = $2 AND u.ref = i.answer_ref AND u.released_at IS NULL
		AND NOT EXISTS (`+includedAnswerServed+`)`, reservationID, AllowanceAnswer); err != nil {
		return fmt.Errorf("economy: an included answer's release: %w", err)
	}
	return nil
}

// AnswersThisMonth is how many agent answers workspaceID's plan includes in the month of at (-1 for no limit) and how
// many of them it has used, for its Plan page.
func AnswersThisMonth(ctx context.Context, q FeeQuerier, workspaceID, plan string, at time.Time) (included, used int64, err error) {
	used, err = allowanceUsed(ctx, q, workspaceID, AllowanceAnswer, "", at)
	return plans.AnswersIncluded(plan), used, err
}
