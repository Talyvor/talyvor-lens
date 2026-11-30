package economy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ExpireTestApproval is B62.13: on a test (synthetic) workspace only, an approved and unused approval is brought to the
// end of its life now, as its 24 hours running out would, so the testers see the agent's retry after it held for a fresh
// approval with no posting. Only its expires_at changes; the next retry runs expireApprovals as it does on any approval
// past its life. Only the synthetic route calls it. ErrApprovalNotFound for a workspace that is not a test one or an
// approval of another workspace; ErrApprovalNotApproved for one that is not approved and still within its life.
func (s *DualTokenStore) ExpireTestApproval(ctx context.Context, workspaceID, approvalID string) (time.Time, error) {
	var expiresAt time.Time
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var status string
		var live bool
		err := tx.QueryRow(ctx, `SELECT a.status, a.expires_at > now()
			FROM agent_approvals a JOIN workspaces w ON w.id = a.workspace_id AND w.synthetic
			WHERE a.id = $1 AND a.workspace_id = $2 FOR UPDATE OF a`, approvalID, workspaceID).Scan(&status, &live)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrApprovalNotFound
		}
		if err != nil {
			return fmt.Errorf("economy: expire test approval: %w", err)
		}
		if status != "approved" || !live {
			return ErrApprovalNotApproved
		}
		if err := tx.QueryRow(ctx, `UPDATE agent_approvals SET expires_at = now() WHERE id = $1 RETURNING expires_at`, approvalID).
			Scan(&expiresAt); err != nil {
			return fmt.Errorf("economy: expire test approval: %w", err)
		}
		return nil
	})
	return expiresAt, err
}
