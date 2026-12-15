package economy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/passkey"
)

// agent_schedules_signed.go — B28.477: LOOSENING A SCHEDULED PAYMENT IS SIGNED, AS A RULES RAISE IS.
//
// Once the workspace has a passkey or device key, an act that lets a schedule pay more than it did takes an assertion
// by one of them over a single-use challenge naming the schedule and exactly that act, as raising an agent's rules
// (B55.13), resuming a paused agent (AuthorizeResume) and a later end date (B28.311) do:
//
//   - creating a schedule (ScheduleCreateChallenge), over its payer and everything it was asked with;
//   - an edit that changes its payee, raises its amount, makes its cadence faster, brings its next tick forward or
//     moves its end later (ScheduleEditChallenge), over the schedule and the edit exactly as asked;
//   - resuming a paused one (ScheduleResumeChallenge), over the schedule.
//
// Pausing, stopping, skipping a tick, a smaller amount, a slower cadence, a later next tick, an earlier end and a new
// memo tighten control or change nothing it pays, and apply at once. A workspace with no key applies every one at once, as before.

// ErrScheduleUnsigned refuses a loosening act on a schedule that carried no assertion.
var ErrScheduleUnsigned = errors.New("creating a scheduled payment, letting one pay more or resuming one is signed with your passkey or your phone: sign this change's challenge")

// ScheduleCreate is a new schedule as its owner asked for it (POST …/agents/{id}/schedules); creating it is signed over
// exactly this. FirstRunAt nil is now.
type ScheduleCreate struct {
	ToAgentID   string     `json:"to_agent_id"`
	ToListingID string     `json:"to_listing_id"`
	ToPayeeID   string     `json:"to_payee_id"`
	AmountULXC  int64      `json:"amount_ulxc"`
	AmountMinor int64      `json:"amount_minor"`
	Currency    string     `json:"currency"`
	Memo        string     `json:"memo"`
	Every       string     `json:"every"`
	FirstRunAt  *time.Time `json:"first_run_at"`
	EndAt       *time.Time `json:"end_at"`
	// B48.13: a standing order out of the agent's crypto wallet: USDC to to_crypto (anything a crypto send takes) on
	// network, amount_minor a tick.
	ToCrypto string `json:"to_crypto,omitempty"`
	Network  string `json:"network,omitempty"`
}

// signedTime writes a nil time as "-" and a time as its microsecond, so two requests sign alike only when they ask alike.
func signedTime(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return strconv.FormatInt(t.UnixMicro(), 10)
}

func signedHash(fields ...string) string {
	h := sha256.Sum256([]byte(strings.Join(fields, "\x00")))
	return hex.EncodeToString(h[:])
}

// scheduleCreatePurpose names the challenge creating in for fromAgentID is signed over.
func scheduleCreatePurpose(fromAgentID string, in ScheduleCreate) string {
	fields := []string{in.ToAgentID, in.ToListingID, in.ToPayeeID,
		strconv.FormatInt(in.AmountULXC, 10), strconv.FormatInt(in.AmountMinor, 10), strings.ToUpper(strings.TrimSpace(in.Currency)),
		in.Memo, in.Every, signedTime(in.FirstRunAt), signedTime(in.EndAt)}
	if in.ToCrypto != "" || in.Network != "" { // B48.13
		fields = append(fields, "crypto", strings.TrimSpace(in.ToCrypto), in.Network)
	}
	return "schedule-create:" + fromAgentID + ":" + signedHash(fields...)
}

// scheduleEditPurpose names the challenge editing scheduleID by e is signed over.
func scheduleEditPurpose(scheduleID string, e ScheduleEdit) string {
	str := func(p *string) string {
		if p == nil {
			return "-"
		}
		return "=" + *p
	}
	num := func(p *int64) string {
		if p == nil {
			return "-"
		}
		return strconv.FormatInt(*p, 10)
	}
	return "schedule-edit:" + scheduleID + ":" + signedHash(str(e.ToAgentID), str(e.ToPayeeID), num(e.AmountULXC), num(e.AmountMinor),
		str(e.Memo), str(e.Every), signedTime(e.NextRunAt), signedTime(e.EndAt))
}

// scheduleResumePurpose names the challenge resuming scheduleID is signed over.
func scheduleResumePurpose(scheduleID string) string { return "schedule-resume:" + scheduleID }

// cadenceRank orders a schedule's every from the most frequent.
func cadenceRank(every string) int {
	switch every {
	case "hour":
		return 0
	case "day":
		return 1
	case "week":
		return 2
	default: // month
		return 3
	}
}

// scheduleEditLoosens is whether was edited to now lets it pay more or sooner: another payee, a bigger amount, a faster
// cadence, an earlier next tick or a later end.
func scheduleEditLoosens(was, now AgentSchedule) bool {
	return was.ToAgentID != now.ToAgentID || was.ToPayeeID != now.ToPayeeID ||
		now.AmountULXC > was.AmountULXC || now.AmountMinor > was.AmountMinor ||
		cadenceRank(now.Every) < cadenceRank(was.Every) || now.NextRunAt.Before(was.NextRunAt) ||
		(was.EndAt != nil && now.EndAt != nil && now.EndAt.After(*was.EndAt))
}

// ScheduleCreateChallenge issues the challenge creating in for fromAgentID is signed over, and the workspace's passkeys
// that may sign it.
func (s *DualTokenStore) ScheduleCreateChallenge(ctx context.Context, workspaceID, fromAgentID string, in ScheduleCreate) (challenge string, credentialIDs []string, err error) {
	return s.agentChallenge(ctx, workspaceID, fromAgentID, scheduleCreatePurpose(fromAgentID, in))
}

// ScheduleEditChallenge issues the challenge editing scheduleID by e is signed over.
func (s *DualTokenStore) ScheduleEditChallenge(ctx context.Context, workspaceID, scheduleID string, e ScheduleEdit) (challenge string, credentialIDs []string, err error) {
	return s.scheduleChallenge(ctx, workspaceID, scheduleID, scheduleEditPurpose(scheduleID, e))
}

// ScheduleResumeChallenge issues the challenge resuming scheduleID is signed over.
func (s *DualTokenStore) ScheduleResumeChallenge(ctx context.Context, workspaceID, scheduleID string) (challenge string, credentialIDs []string, err error) {
	return s.scheduleChallenge(ctx, workspaceID, scheduleID, scheduleResumePurpose(scheduleID))
}

// scheduleChallenge issues a challenge for purpose, an act on workspaceID's running or paused schedule scheduleID.
func (s *DualTokenStore) scheduleChallenge(ctx context.Context, workspaceID, scheduleID, purpose string) (string, []string, error) {
	var ok bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_payment_schedules WHERE id = $1 AND workspace_id = $2 AND active)`,
		scheduleID, workspaceID).Scan(&ok); err != nil {
		return "", nil, fmt.Errorf("economy: schedule challenge: %w", err)
	}
	if !ok {
		return "", nil, ErrScheduleNotFound
	}
	return s.agentChallenge(ctx, workspaceID, "", purpose)
}

// AuthorizeScheduleCreate lets creating in for fromAgentID through: at once for a workspace with no passkey or device
// key, and otherwise only with a's assertion over ScheduleCreateChallenge's challenge, which it spends. A retry under
// the Idempotency-Key that already made its schedule (B28.72) creates nothing (earlierSchedule answers it, or refuses
// another body under that key) and needs no second signature. A listing's schedule is never made under the key, so it is
// always signed.
func (s *DualTokenStore) AuthorizeScheduleCreate(ctx context.Context, workspaceID, fromAgentID string, in ScheduleCreate, a *passkey.Assertion) error {
	if id, keyed := keyedID(ctx, "sch_", "agent_schedule", workspaceID, fromAgentID); keyed && in.ToListingID == "" {
		var made bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_payment_schedules WHERE id = $1 AND workspace_id = $2)`,
			id, workspaceID).Scan(&made); err != nil {
			return fmt.Errorf("economy: create schedule: %w", err)
		}
		if made {
			return nil
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.authorizeLooserTx(ctx, tx, workspaceID, scheduleCreatePurpose(fromAgentID, in), a, ErrScheduleUnsigned); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// authorizeScheduleEditTx lets editing was by e to now through inside EditAgentSchedule's transaction: at once when it
// tightens control or changes nothing it pays, and otherwise as authorizeLooserTx does.
func (s *DualTokenStore) authorizeScheduleEditTx(ctx context.Context, tx pgx.Tx, workspaceID string, was, now AgentSchedule, e ScheduleEdit, a *passkey.Assertion) error {
	if !scheduleEditLoosens(was, now) {
		return nil
	}
	return s.authorizeLooserTx(ctx, tx, workspaceID, scheduleEditPurpose(was.ID, e), a, ErrScheduleUnsigned)
}
