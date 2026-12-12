package economy

import (
	"context"
	"errors"
	"fmt"
)

// money_live_key.go — B58.7: NO LIVE PAYMENT BY A PERSON UNTIL THE WORKSPACE HAS A KEY.
//
// A person's signature is asked for only once the workspace has a passkey or a phone key (B54.33), so a workspace with
// none paid on its web session alone. Live money now waits for a live key: a person's payment to a payee, a payout batch
// approved, a pull under a mandate and an agent's request approved, each of live money, is refused before anything is
// posted while the workspace has no passkey and no phone key that can sign (none removed or revoked). Test money is
// unchanged, so a workspace with no key keeps paying in the Sandbox.

// ErrKeyBeforeLivePayment: live money moves at a person's word and the workspace has no live passkey or phone key.
var ErrKeyBeforeLivePayment = errors.New("Add a passkey or your phone before your first payment.") //nolint:staticcheck // ST1005: shown to a person as this sentence (B58.7)

// liveKeyFirst refuses funding that is live while workspaceID has no live passkey and no live device key.
func liveKeyFirst(ctx context.Context, q pgxDB, workspaceID, funding string) error {
	if funding != FundingLive {
		return nil
	}
	var live bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workspace_passkeys WHERE workspace_id = $1 AND removed_at IS NULL AND revoked_at IS NULL)
		OR EXISTS (SELECT 1 FROM workspace_device_keys WHERE workspace_id = $1 AND revoked_at IS NULL)`, workspaceID).Scan(&live); err != nil {
		return fmt.Errorf("economy: passkeys: %w", err)
	}
	if !live {
		return ErrKeyBeforeLivePayment
	}
	return nil
}

// approvalsLiveKeyFirst is liveKeyFirst for approving ids: refused when any of them is paid from live money.
func approvalsLiveKeyFirst(ctx context.Context, q pgxDB, workspaceID string, ids []string) error {
	var live bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_approvals WHERE workspace_id = $1 AND id = ANY($2) AND paid_from_funding = $3)`,
		workspaceID, ids, FundingLive).Scan(&live); err != nil {
		return fmt.Errorf("economy: decide approval: %w", err)
	}
	if !live {
		return nil
	}
	return liveKeyFirst(ctx, q, workspaceID, FundingLive)
}

// unclearedLive refuses live funding for capability key while no clearance lets it take real money anywhere (B17.500):
// said before a key is asked for, since a key added for it would sign a payment that still could not be made.
func unclearedLive(ctx context.Context, q pgxDB, funding, key string) error {
	c, ok := CapabilityByKey(key)
	if funding != FundingLive || !ok || c.Class == ClassGreen {
		return nil
	}
	countries, err := clearanceCountries(ctx, q, c.Key)
	if err != nil {
		return err
	}
	if countries == nil {
		return fmt.Errorf("a payment of live money is refused: %w", &CapabilityRefusal{Capability: c})
	}
	return nil
}

// looserLiveKeyFirst (B71.1) is liveKeyFirst for a change that widens what workspaceID's agents may spend — rules
// loosened, a boost, a schedule made, paying more or resumed, an agent resumed. A signature over one is asked only once
// the workspace has a key, so with none a session alone, opened with a code sent by text or email, could let an agent
// pay more live money with nobody's signature. It is refused while any account of the workspace has held live money and
// no passkey or phone key can sign; a workspace that has only ever held test money changes its agents as before.
func looserLiveKeyFirst(ctx context.Context, q pgxDB, workspaceID string) error {
	var live bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM money_accounts a JOIN money_postings p ON p.account_id = a.id
		WHERE a.workspace_id = $1 AND p.funding = $2)`, workspaceID, FundingLive).Scan(&live); err != nil {
		return fmt.Errorf("economy: live money: %w", err)
	}
	if !live {
		return nil
	}
	return liveKeyFirst(ctx, q, workspaceID, FundingLive)
}
