package economy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/passkey"
)

// agent_end_dates.go — B28.311: an agent can be given an end date; at it the agent pauses and its balance sweeps back.
//
// THE DATE. Its owner sets ends_at (UpdateAgent's EndsAt), in the future, or clears it. From the moment it passes
// every movement of the agent's own is refused (refuseIfPaused), whether or not the sweep has run yet. A first date, or
// an earlier one, tightens control and applies at once, as pausing does. Clearing it or moving it later loosens control
// as resuming does: once the workspace has a passkey or device key it takes an assertion by one of them over a
// single-use challenge naming the agent and exactly the new date (EndDateChallenge), as AuthorizeResume does.
//
// THE SWEEP. EndAgentsDue, run each minute by the leader, ends every agent whose date has passed, under its lock: it is
// paused with the date as its reason, its Know Your Agent credential is revoked, its whole balance goes back to the
// workspace as one withdraw entry, and ended_at is set, in ONE transaction. Then what archiving needs empty is emptied
// too, each in its own entry: each of its currency accounts goes back to the company's account in its currency as one
// agent_funding_back entry (MoveAgentMoney). What cannot move without its owner is left where it is — its crypto
// wallet, which only the person's passkey sweeps (B48.15), or a currency account with no open company account to go
// back to — the agent is refused all the same, and the agent lists each as end_left for its owner to move. Its pots are
// left as they are: a pot may be locked, and its owner moves it. A refund that lands on an ended agent later (a request
// in flight that settles) is swept on the next pass, in its own entry. An archived agent was swept when it was archived.
//
// Giving an ended agent a new date clears ended_at and end_left; it stays paused until its owner resumes it.

// AgentEnd is what the sweep did to one agent at its end date.
type AgentEnd struct {
	WorkspaceID string    `json:"workspace_id"`
	AgentID     string    `json:"agent_id"`
	SweptULXC   int64     `json:"swept_ulxc"` // the balance moved back to the workspace, in one withdraw entry
	EndsAt      time.Time `json:"ends_at"`
	// Accounts are its currency accounts swept back to the company's, one agent_funding_back entry each.
	Accounts []AgentFunding `json:"accounts,omitempty"`
	// Left is what could not move without its owner, as the agent lists it.
	Left []AgentEndLeft `json:"left,omitempty"`
}

// AgentEndLeft is one balance an ended agent still holds because the sweep could not move it: a currency account
// (AccountID, Currency, Funding, AmountMinor) or its crypto wallet (Network).
type AgentEndLeft struct {
	What        string `json:"what"` // account or crypto_wallet
	AccountID   string `json:"account_id,omitempty"`
	Currency    string `json:"currency,omitempty"`
	Funding     string `json:"funding,omitempty"`
	AmountMinor int64  `json:"amount_minor,omitempty"`
	Network     string `json:"network,omitempty"`
	Why         string `json:"why"`
}

// endedReason is the pause reason an agent ended at endsAt carries.
func endedReason(endsAt time.Time) string {
	return "its end date, " + endsAt.UTC().Format("2 Jan 2006 15:04 UTC") + ", has passed"
}

// endDatePurpose names the challenge giving agentID the end date endsAt (nil: none) is signed over.
func endDatePurpose(agentID string, endsAt *time.Time) string {
	if endsAt == nil {
		return "end-date:" + agentID + ":none"
	}
	return fmt.Sprintf("end-date:%s:%d", agentID, endsAt.UnixMicro())
}

// EndDateChallenge issues the challenge giving agentID the later end date endsAt, or none, is signed over, and the
// workspace's passkeys that may sign it.
func (s *DualTokenStore) EndDateChallenge(ctx context.Context, workspaceID, agentID string, endsAt *time.Time) (challenge string, credentialIDs []string, err error) {
	return s.agentChallenge(ctx, workspaceID, agentID, endDatePurpose(agentID, endsAt))
}

// setAgentEndsAt sets or, with nil, clears agentID's end date inside UpdateAgent's transaction. A date must be in the
// future, and an archived agent takes none. One that loosens control — none, or later than the date it has — takes a's
// assertion over EndDateChallenge's challenge once the workspace has a key, and is refused while it is locked down.
func (s *DualTokenStore) setAgentEndsAt(ctx context.Context, tx pgx.Tx, workspaceID, agentID string, endsAt *time.Time, a *passkey.Assertion) error {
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
	var current *time.Time
	if err := tx.QueryRow(ctx, `SELECT ends_at FROM agent_accounts WHERE id = $1 AND workspace_id = $2`, agentID, workspaceID).Scan(&current); errors.Is(err, pgx.ErrNoRows) {
		return ErrAgentNotFound
	} else if err != nil {
		return fmt.Errorf("economy: agent end date: %w", err)
	}
	if current != nil && (endsAt == nil || endsAt.After(*current)) {
		if err := refuseIfLockedDown(ctx, tx, workspaceID); err != nil { // B41.116
			return err
		}
		if err := s.authorizeLooserTx(ctx, tx, workspaceID, endDatePurpose(agentID, endsAt), a, ErrPasskeyRequired); err != nil { // B71.1
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_accounts SET ends_at = $2, ended_at = NULL, end_left = NULL WHERE id = $1`, agentID, endsAt); err != nil {
		return fmt.Errorf("economy: agent end date: %w", err)
	}
	return nil
}

// EndAgentsDue ends every agent whose end date is at or before at and that is not yet ended, and sweeps again any
// ended agent a later refund left with a balance, or a currency account with a company account to go back to that still
// holds something (live money stays until it may move, listed in end_left each pass). It returns what it moved, an agent
// at a time.
func (s *DualTokenStore) EndAgentsDue(ctx context.Context, at time.Time) ([]AgentEnd, error) {
	rows, err := s.pool.Query(ctx, `SELECT a.workspace_id, a.id FROM agent_accounts a
		WHERE a.ends_at <= $1 AND a.archived_at IS NULL AND (a.ended_at IS NULL
		  OR EXISTS (SELECT 1 FROM agent_account_balances b
		    WHERE b.workspace_id = a.workspace_id AND b.account = 'agent:' || a.id AND b.balance_ulxc > 0)
		  OR EXISTS (SELECT 1 FROM money_accounts m JOIN money_account_balances mb ON mb.account_id = m.id
		    JOIN money_accounts c ON c.workspace_id = m.workspace_id AND c.currency = m.currency AND c.purpose = 'company' AND c.status = 'open'
		    WHERE m.workspace_id = a.workspace_id AND m.agent_id = a.id AND m.purpose = 'agent' AND m.status = 'open'
		      AND mb.balance_minor > 0))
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

// endAgent ends one agent: its own balance and its pause in one transaction, under its lock, then its currency
// accounts. moved is false when, re-read under the lock, it was not due after all or there was nothing to do.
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
	if err := tx.Commit(ctx); err != nil {
		return end, false, err
	}
	if err := s.sweepAgentAccountsAtEnd(ctx, &end, at); err != nil {
		return end, false, err
	}
	return end, !ended || end.SweptULXC > 0 || len(end.Accounts) > 0, nil
}

// sweepAgentAccountsAtEnd moves each of the ended agent's currency accounts back to the company's, one entry each, and
// records on the agent what it could not move: what MoveAgentMoney refuses, and its crypto wallet while it holds anything.
func (s *DualTokenStore) sweepAgentAccountsAtEnd(ctx context.Context, end *AgentEnd, at time.Time) error {
	rows, err := s.pool.Query(ctx, `SELECT m.id, m.currency, b.funding, b.balance_minor FROM money_accounts m
		JOIN money_account_balances b ON b.account_id = m.id
		WHERE m.workspace_id = $1 AND m.agent_id = $2 AND m.purpose = 'agent' AND b.balance_minor > 0
		ORDER BY m.currency, m.id, b.funding`, end.WorkspaceID, end.AgentID)
	if err != nil {
		return fmt.Errorf("economy: end agent accounts: %w", err)
	}
	held, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (AgentEndLeft, error) {
		l := AgentEndLeft{What: "account"}
		return l, r.Scan(&l.AccountID, &l.Currency, &l.Funding, &l.AmountMinor)
	})
	if err != nil {
		return fmt.Errorf("economy: end agent accounts: %w", err)
	}
	for _, h := range held {
		// MoveAgentMoney's key holds the accounts; the funding is in it here, so a test and a live balance in one
		// account are two entries, never a replay of each other.
		key := fmt.Sprintf("end:%d:%s:%d", end.EndsAt.Unix(), h.Funding, at.UnixNano())
		f, err := s.MoveAgentMoney(ctx, end.WorkspaceID, h.AccountID, ToCompany, h.AmountMinor, h.Funding, key, "its end date")
		if err != nil {
			h.Why = err.Error()
			end.Left = append(end.Left, h)
			continue
		}
		end.Accounts = append(end.Accounts, f)
	}
	switch network, err := s.walletHeldOn(ctx, end.WorkspaceID, end.AgentID); {
	case err != nil:
		end.Left = append(end.Left, AgentEndLeft{What: "crypto_wallet", Why: err.Error()})
	case network != "":
		end.Left = append(end.Left, AgentEndLeft{What: "crypto_wallet", Network: network, Why: ErrAgentWalletHeld.Error()})
	}
	var left any
	if len(end.Left) > 0 {
		b, err := json.Marshal(end.Left)
		if err != nil {
			return err
		}
		left = string(b)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE agent_accounts SET end_left = $2::jsonb WHERE id = $1 AND ended_at IS NOT NULL`, end.AgentID, left); err != nil {
		return fmt.Errorf("economy: end agent accounts: %w", err)
	}
	return nil
}
