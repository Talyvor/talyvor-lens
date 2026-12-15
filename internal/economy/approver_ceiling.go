package economy

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// approver_ceiling.go — B28.316: AN APPROVER CAN APPROVE ONLY UP TO A CEILING.
//
// The owner gives a person's role (workspace_roles) a ceiling: the most they may approve, in one currency. An approval
// worth more than it, valued in the ceiling's currency rounded up, is refused to that person and stays pending, for the
// owner or someone whose ceiling covers it; one whose value cannot be found counts as over it. The ceiling is read, and
// held, in the deciding transaction, so one the owner lowers is in force at once. A decline moves nothing and is never
// refused. The owner, and a role with no ceiling, approve as before.

// ErrOverApproverCeiling: a person in a role tried to approve more than their ceiling.
var ErrOverApproverCeiling = errors.New("economy: this payment is over your approval limit, so it stays waiting for someone whose limit covers it")

// ApproverCeilingError is ErrOverApproverCeiling with the ceiling it is over.
type ApproverCeilingError struct {
	Minor    int64
	Currency string
}

func (e *ApproverCeilingError) Error() string {
	return ErrOverApproverCeiling.Error() + " (" + strconv.FormatInt(e.Minor, 10) + " " + e.Currency + " in minor units)"
}

func (e *ApproverCeilingError) Unwrap() error { return ErrOverApproverCeiling }

type roleApproverKey struct{}

// WithRoleApprover carries the person deciding an approval through a role in the workspace, by their role session's
// person key, so their ceiling holds. The owner's own session carries none.
func WithRoleApprover(ctx context.Context, personKey string) context.Context {
	if personKey == "" {
		return ctx
	}
	return context.WithValue(ctx, roleApproverKey{}, personKey)
}

func roleApproverFrom(ctx context.Context) string {
	who, _ := ctx.Value(roleApproverKey{}).(string)
	return who
}

// checkApproverCeiling runs inside tx before approvalID, pending, is approved: an *ApproverCeilingError when the person
// in ctx approves through a role whose ceiling it is worth more than. It does nothing for anyone else, or for an approval
// that is not pending, which the decision itself then finds.
func (s *DualTokenStore) checkApproverCeiling(ctx context.Context, tx pgx.Tx, workspaceID, approvalID string) error {
	who := roleApproverFrom(ctx)
	if who == "" {
		return nil
	}
	var ceiling SecondApprover
	err := tx.QueryRow(ctx, `SELECT approval_ceiling_minor, approval_ceiling_currency FROM workspace_roles
		WHERE workspace_id = $1 AND person_key = $2 FOR SHARE`, workspaceID, who).Scan(&ceiling.AboveMinor, &ceiling.Currency)
	if errors.Is(err, pgx.ErrNoRows) { // auth admitted the session on its role row; none here is no ceiling
		return nil
	}
	if err != nil {
		return fmt.Errorf("economy: approver ceiling: %w", err)
	}
	if ceiling.AboveMinor == 0 {
		return nil
	}
	ap, err := scanAgentApproval(tx.QueryRow(ctx, `SELECT `+agentApprovalColumns+` FROM agent_approvals
		WHERE id = $1 AND workspace_id = $2 AND status = 'pending'`, approvalID, workspaceID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("economy: approver ceiling: %w", err)
	}
	over := s.overLine(ctx, workspaceID, ceiling, 0, "", ap.AmountULXC)
	if p := ap.PaidFrom; p != nil {
		over = s.overLine(ctx, workspaceID, ceiling, p.AmountMinor, p.Currency, ap.AmountULXC)
	}
	if over {
		return &ApproverCeilingError{Minor: ceiling.AboveMinor, Currency: ceiling.Currency}
	}
	return nil
}
