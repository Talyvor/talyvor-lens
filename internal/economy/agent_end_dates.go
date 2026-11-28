package economy

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// agent_end_dates.go — B28.311: an agent can be given an end date; at it the agent pauses and its balance sweeps back.
//
// THE DATE. Its owner sets ends_at (UpdateAgent's EndsAt), in the future, or clears it. From the moment it passes
// every movement of the agent's own is refused (refuseIfPaused), whether or not the sweep has run yet.
//
// THE SWEEP. EndAgentsDue, run each minute by the leader, ends every agent whose date has passed, each in ONE
// transaction under its lock: it is paused with the date as its reason, its Know Your Agent credential is revoked, its
// whole balance goes back to the workspace as one withdraw entry, and ended_at is set. Its pots are left as they are:
// a pot may be locked, and its owner moves it. A refund that lands on an ended agent later (a request in flight that
// settles) is swept on the next pass, in its own withdraw entry. An archived agent was swept when it was archived.
//
// Giving an ended agent a new date clears ended_at; it stays paused until its owner resumes it.

// AgentEnd is what the sweep did to one agent at its end date.
type AgentEnd struct {
	WorkspaceID string    `json:"workspace_id"`
	AgentID     string    `json:"agent_id"`
	SweptULXC   int64     `json:"swept_ulxc"` // the balance moved back to the workspace, in one withdraw entry
	EndsAt      time.Time `json:"ends_at"`
}

// endedReason is the pause reason an agent ended at endsAt carries.
func endedReason(endsAt time.Time) string {
	return "its end date, " + endsAt.UTC().Format("2 Jan 2006 15:04 UTC") + ", has passed"
}

// setAgentEndsAt sets or, with nil, clears agentID's end date inside UpdateAgent's transaction. A date must be in the
// future, and an archived agent takes none.
func setAgentEndsAt(ctx context.Context, tx pgx.Tx, workspaceID, agentID string, endsAt *time.Time) error {
	if err := lockAgent(ctx, tx, workspaceID, agentID); err != nil {
		return err
	}
	if endsAt != nil {
		if err := requireNotArchived(ctx, tx, agentID); err != nil {
			return fmt.Errorf("%w: an archived agent takes no end date", ErrAgentDetails)
		}
		var past bool
		if err := tx.QueryRow(ctx, `SELECT $1::timestamptz <= now()`, *endsAt).Scan(&past); err != nil {
			return fmt.Errorf("economy: agent end date: %w", err)
		}
		if past {
			return fmt.Errorf("%w: an end date must be in the future", ErrAgentDetails)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_accounts SET ends_at = $2, ended_at = NULL WHERE id = $1`, agentID, endsAt); err != nil {
		return fmt.Errorf("economy: agent end date: %w", err)
	}
	return nil
}

// EndAgentsDue ends every agent whose end date is at or before at and that is not yet ended, and sweeps again any
// ended agent a later refund left with a balance. It returns what it moved, an agent at a time.
func (s *DualTokenStore) EndAgentsDue(ctx context.Context, at time.Time) ([]AgentEnd, error) {
	rows, err := s.pool.Query(ctx, `SELECT a.workspace_id, a.id FROM agent_accounts a
		WHERE a.ends_at <= $1 AND a.archived_at IS NULL AND (a.ended_at IS NULL OR EXISTS (SELECT 1 FROM agent_account_balances b
		  WHERE b.workspace_id = a.workspace_id AND b.account = 'agent:' || a.id AND b.balance_ulxc > 0))
		ORDER BY a.ends_at, a.id`, at)
	if err != nil {
		return nil, fmt.Errorf("economy: agents due to end: %w", err)
	}
	type due struct{ ws, id string }
	dues, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (due, error) {
		var d due
		return d, r.Scan(&d.ws, &d.id)
	})
	if err != nil {
		return nil, fmt.Errorf("economy: agents due to end: %w", err)
	}
	var out []AgentEnd
	for _, d := range dues {
		end, moved, err := s.endAgent(ctx, d.ws, d.id, at)
		if err != nil {
			return out, err
		}
		if moved {
			out = append(out, end)
		}
	}
	return out, nil
}

// endAgent ends one agent in one transaction, under its lock; moved is false when, re-read under the lock, it was
// not due after all or there was nothing to do.
func (s *DualTokenStore) endAgent(ctx context.Context, workspaceID, agentID string, at time.Time) (AgentEnd, bool, error) {
	end := AgentEnd{WorkspaceID: workspaceID, AgentID: agentID}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return end, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockAgent(ctx, tx, workspaceID, agentID); err != nil {
		return end, false, err
	}
	var endsAt *time.Time
	var ended, archived bool
	if err := tx.QueryRow(ctx, `SELECT ends_at, ended_at IS NOT NULL, archived_at IS NOT NULL FROM agent_accounts WHERE id = $1`,
		agentID).Scan(&endsAt, &ended, &archived); err != nil {
		return end, false, fmt.Errorf("economy: end agent: %w", err)
	}
	if endsAt == nil || endsAt.After(at) || archived {
		return end, false, nil
	}
	end.EndsAt = *endsAt
	bal, err := accountBalance(ctx, tx, workspaceID, agentAccount(agentID))
	if err != nil {
		return end, false, err
	}
	if ended && bal <= 0 {
		return end, false, nil
	}
	if bal > 0 {
		ref := fmt.Sprintf("end:%s:%d", agentID, endsAt.Unix())
		if ended {
			ref = fmt.Sprintf("end:%s:%d:%d", agentID, endsAt.Unix(), at.UnixNano())
		}
		if err := postEntry(ctx, tx, workspaceID, "withdraw", ref, leg{agentAccount(agentID), -bal}, leg{"workspace", bal}); err != nil {
			return end, false, err
		}
		end.SweptULXC = bal
	}
	if !ended {
		if _, err := tx.Exec(ctx, `UPDATE agent_accounts SET paused_at = COALESCE(paused_at, now()),
			paused_reason = CASE WHEN paused_at IS NULL THEN $2 ELSE paused_reason END, ended_at = now() WHERE id = $1`,
			agentID, endedReason(*endsAt)); err != nil {
			return end, false, fmt.Errorf("economy: end agent: %w", err)
		}
		if err := revokeAgentKYA(ctx, tx, agentID, KYARevokedFrozen); err != nil { // B30.5
			return end, false, err
		}
	}
	return end, true, tx.Commit(ctx)
}
