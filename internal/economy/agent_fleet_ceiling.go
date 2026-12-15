package economy

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/passkey"
)

// agent_fleet_ceiling.go — B28.337: A CEILING ACROSS ALL AGENTS THAT PAUSES THEM ALL WHEN REACHED.
//
// An owner sets the most all of a workspace's agents together may spend in a calendar month (UTC), in µLXC, counted as
// each agent's own monthly limit counts its spend (agentSpentIn). Every hold, debit and payment of any of its agents is
// judged against it in the movement's own transaction, holding the ceiling's row so two agents cannot both slip under
// it: one that would take the fleet past the ceiling is refused and writes nothing, and the one that reaches it pauses
// every agent (the workspace-wide pause of B19.7, with the ceiling as its reason), so the next hold on any agent writes
// nothing until the owner resumes them. Lowering or setting a ceiling is instant; raising or clearing one loosens it
// and is signed, as resuming is (B41.108). Class: rules_approvals_statements_pots, GREEN — nothing here moves money.

// ErrFleetCeilingUnsigned refuses raising or clearing the ceiling with no assertion in a workspace that has a passkey
// or device key.
var ErrFleetCeilingUnsigned = errors.New("raising or removing the ceiling on all your agents is signed with your passkey or your phone: sign this change's challenge")

// FleetCeiling is a workspace's ceiling on all its agents this month, and what they have spent against it.
type FleetCeiling struct {
	MonthlyCeilingULXC int64     `json:"monthly_ceiling_ulxc"` // 0: none
	SpentULXC          int64     `json:"spent_ulxc"`           // by all its agents since MonthFrom
	MonthFrom          time.Time `json:"month_from"`
	Reached            bool      `json:"reached"`
	AllPaused          bool      `json:"all_paused"`
	AllPausedReason    string    `json:"all_paused_reason,omitempty"`
}

// FleetCeilingJudgement is what setting the ceiling to a value would do: whether it loosens it and, when it does, the
// challenge a signature over it answers.
type FleetCeilingJudgement struct {
	Looser           bool     `json:"looser"`
	Challenge        string   `json:"challenge,omitempty"`
	AllowCredentials []string `json:"allow_credentials"`
}

func fleetCeilingPurpose(ceiling int64) string {
	return "fleet-ceiling:" + strconv.FormatInt(ceiling, 10)
}

func fleetMonthFrom(at time.Time) time.Time {
	at = at.UTC()
	return time.Date(at.Year(), at.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// fleetCeilingReason is the pause's reason when the ceiling is reached; the book and the refusals show it.
func fleetCeilingReason(ceiling int64) string {
	return "the ceiling of " + LXCMoney(ceiling) + " this month on all agents was reached"
}

// fleetSpentSince is what all of a workspace's agents have spent since `since`, in µLXC.
func fleetSpentSince(ctx context.Context, tx pgx.Tx, workspaceID string, since time.Time) (int64, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM agent_accounts WHERE workspace_id = $1`, workspaceID)
	if err != nil {
		return 0, fmt.Errorf("economy: the fleet's agents: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, fmt.Errorf("economy: the fleet's agents: %w", err)
	}
	var total int64
	for _, id := range ids {
		spent, err := agentSpentIn(ctx, tx, workspaceID, id, since, "")
		if err != nil {
			return 0, fmt.Errorf("economy: the fleet's spend: %w", err)
		}
		total += spent.ulxc
	}
	return total, nil
}

// pauseFleetAtCeiling pauses every agent of the workspace, in tx, giving the ceiling as the reason; a pause already in
// force keeps its own reason.
func pauseFleetAtCeiling(ctx context.Context, tx pgx.Tx, workspaceID string, ceiling int64) error {
	tag, err := tx.Exec(ctx, `INSERT INTO agent_workspace_pauses (workspace_id, reason) VALUES ($1, $2) ON CONFLICT (workspace_id) DO NOTHING`,
		workspaceID, fleetCeilingReason(ceiling))
	if err != nil {
		return fmt.Errorf("economy: pause every agent at the ceiling: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	return revokeWorkspaceKYA(ctx, tx, workspaceID, KYARevokedFrozen)
}

// fleetCeilingCrossed is the refusal of a movement that would take the fleet past its ceiling: an ErrAgentRule.
type fleetCeilingCrossed struct {
	ceiling int64
	refusal error
}

func (e fleetCeilingCrossed) Error() string { return e.refusal.Error() }
func (e fleetCeilingCrossed) Unwrap() error { return e.refusal }

// pauseFleetPastCeiling pauses every agent after a movement past the ceiling was refused. The refused movement's
// transaction rolls back, so the pause is its own; it waits for no lock longer than a moment, and one it could not make
// is made by the next movement refused.
func (s *DualTokenStore) pauseFleetPastCeiling(ctx context.Context, workspaceID string, ceiling int64) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
		return
	}
	if pauseFleetAtCeiling(ctx, tx, workspaceID, ceiling) == nil {
		_ = tx.Commit(ctx)
	}
}

// enforceFleetCeiling judges a movement of amount µLXC by any of the workspace's agents against its ceiling, inside the
// movement's transaction: refused past it (fleetCeilingCrossed), and every agent paused when it reaches it. The ceiling's row stays locked
// until the movement commits, so the agents' movements are judged one at a time. A workspace with no ceiling passes.
func enforceFleetCeiling(ctx context.Context, tx pgx.Tx, workspaceID string, amount int64, at time.Time) error {
	var ceiling int64
	err := tx.QueryRow(ctx, `SELECT monthly_ceiling_ulxc FROM agent_fleet_ceilings WHERE workspace_id = $1 FOR UPDATE`,
		workspaceID).Scan(&ceiling)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("economy: the fleet's ceiling: %w", err)
	}
	if at.IsZero() {
		at = time.Now()
	}
	spent, err := fleetSpentSince(ctx, tx, workspaceID, fleetMonthFrom(at))
	if err != nil {
		return err
	}
	if spent+amount > ceiling {
		return fleetCeilingCrossed{ceiling: ceiling, refusal: ruleRefusal(
			"all your agents together have spent %s of their ceiling of %s this month, and this would cost up to %s",
			LXCMoney(spent), LXCMoney(ceiling), LXCMoney(amount))}
	}
	if spent+amount == ceiling {
		return pauseFleetAtCeiling(ctx, tx, workspaceID, ceiling)
	}
	return nil
}

// GetFleetCeiling reads the workspace's ceiling on all its agents and what they have spent against it this month.
func (s *DualTokenStore) GetFleetCeiling(ctx context.Context, workspaceID string) (FleetCeiling, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return FleetCeiling{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return readFleetCeiling(ctx, tx, workspaceID)
}

func readFleetCeiling(ctx context.Context, tx pgx.Tx, workspaceID string) (FleetCeiling, error) {
	f := FleetCeiling{MonthFrom: fleetMonthFrom(time.Now())}
	var paused *time.Time
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT monthly_ceiling_ulxc FROM agent_fleet_ceilings WHERE workspace_id = $1), 0),
		(SELECT paused_at FROM agent_workspace_pauses WHERE workspace_id = $1),
		COALESCE((SELECT reason FROM agent_workspace_pauses WHERE workspace_id = $1), '')`,
		workspaceID).Scan(&f.MonthlyCeilingULXC, &paused, &f.AllPausedReason); err != nil {
		return FleetCeiling{}, fmt.Errorf("economy: the fleet's ceiling: %w", err)
	}
	f.AllPaused = paused != nil
	if !f.AllPaused {
		f.AllPausedReason = ""
	}
	spent, err := fleetSpentSince(ctx, tx, workspaceID, f.MonthFrom)
	if err != nil {
		return FleetCeiling{}, err
	}
	f.SpentULXC = spent
	f.Reached = f.MonthlyCeilingULXC > 0 && spent >= f.MonthlyCeilingULXC
	return f, nil
}

// FleetCeilingChallenge answers what setting the ceiling to ceiling µLXC (0: none) would do and, when it loosens the
// one in force, issues the challenge a save of exactly that value is signed over.
func (s *DualTokenStore) FleetCeilingChallenge(ctx context.Context, workspaceID string, ceiling int64) (FleetCeilingJudgement, error) {
	if ceiling < 0 {
		return FleetCeilingJudgement{}, ruleRefusal("the ceiling on all agents cannot be negative")
	}
	var was int64
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE((SELECT monthly_ceiling_ulxc FROM agent_fleet_ceilings WHERE workspace_id = $1), 0)`,
		workspaceID).Scan(&was); err != nil {
		return FleetCeilingJudgement{}, fmt.Errorf("economy: the fleet's ceiling: %w", err)
	}
	j := FleetCeilingJudgement{Looser: limitLoosened(was, ceiling), AllowCredentials: []string{}}
	if !j.Looser {
		return j, nil
	}
	var err error
	j.Challenge, j.AllowCredentials, err = s.agentChallenge(ctx, workspaceID, "", fleetCeilingPurpose(ceiling))
	return j, err
}

// SetFleetCeiling sets the most all of the workspace's agents together may spend this month, in µLXC; 0 clears it.
// Setting or lowering it is instant, and when the agents have already spent it every agent is paused at once; raising
// or clearing it commits only with a's assertion over FleetCeilingChallenge's challenge for this same value, when the
// workspace has a passkey or device key.
func (s *DualTokenStore) SetFleetCeiling(ctx context.Context, workspaceID string, ceiling int64, a *passkey.Assertion) (FleetCeiling, error) {
	if ceiling < 0 {
		return FleetCeiling{}, ruleRefusal("the ceiling on all agents cannot be negative")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return FleetCeiling{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var was int64
	err = tx.QueryRow(ctx, `SELECT monthly_ceiling_ulxc FROM agent_fleet_ceilings WHERE workspace_id = $1 FOR UPDATE`, workspaceID).Scan(&was)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return FleetCeiling{}, fmt.Errorf("economy: the fleet's ceiling: %w", err)
	}
	if limitLoosened(was, ceiling) {
		if err := refuseIfLockedDown(ctx, tx, workspaceID); err != nil {
			return FleetCeiling{}, err
		}
		if err := s.authorizeLooserTx(ctx, tx, workspaceID, fleetCeilingPurpose(ceiling), a, ErrFleetCeilingUnsigned); err != nil {
			return FleetCeiling{}, err
		}
	}
	if ceiling == 0 {
		_, err = tx.Exec(ctx, `DELETE FROM agent_fleet_ceilings WHERE workspace_id = $1`, workspaceID)
	} else {
		_, err = tx.Exec(ctx, `INSERT INTO agent_fleet_ceilings (workspace_id, monthly_ceiling_ulxc) VALUES ($1, $2)
			ON CONFLICT (workspace_id) DO UPDATE SET monthly_ceiling_ulxc = EXCLUDED.monthly_ceiling_ulxc, updated_at = now()`,
			workspaceID, ceiling)
	}
	if err != nil {
		return FleetCeiling{}, fmt.Errorf("economy: set the fleet's ceiling: %w", err)
	}
	f, err := readFleetCeiling(ctx, tx, workspaceID)
	if err != nil {
		return FleetCeiling{}, err
	}
	if f.Reached && !f.AllPaused {
		if err := pauseFleetAtCeiling(ctx, tx, workspaceID, ceiling); err != nil {
			return FleetCeiling{}, err
		}
		f.AllPaused, f.AllPausedReason = true, fleetCeilingReason(ceiling)
	}
	return f, tx.Commit(ctx)
}
