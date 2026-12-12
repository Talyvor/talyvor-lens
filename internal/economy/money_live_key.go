package economy

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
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

// B71.3 — NO LIVE MONEY TO AN AGENT UNTIL ITS WORKSPACE HAS A KEY.
//
// B71.1 refuses a change that widens what an agent may spend while its workspace has held live money and has no key, so
// one that had never held any could loosen an agent's rules first, on a session alone, and have live money reach the
// agent after. Live money now reaches an agent only once its workspace has a live passkey or phone key. Moved to it from
// an account Talyvor holds — the company's (an owner's move, an allowance, a task budget), another agent's, another
// workspace's, or suspense — it is refused with B58.7's sentence before anything is kept. Paid to it from outside, where
// it cannot be refused — a payment in quoting its reference or paid to its account's details, a card payment of an
// invoice it issued, an Instant transfer to it — it lands in the company account in its currency instead
// (keylessAgentHold), where no agent spends it and no person pays it out without a key (B58.7); the owner moves it to the
// agent once a key is added. A wallet move into its account (a top-up by card or bank, from another wallet, a convert)
// waits for a key before a partner is asked. Money coming back to an agent (a refund, a payment returned, a hold
// released), its crypto wallet's account, which nothing in Lens spends, and test money are unchanged.

// heldAccount is an account an entry posts to, as postMoneyTx holds it open: its parent is its company account, and
// agent the agent it is for, if any.
type heldAccount struct{ currency, status, purpose, parent, workspace, agent string }

// agentLiveKeyFirst refuses live postings that move money into an agent's account from an account Talyvor holds that is
// not the agent's — a company, agent, pot or suspense account — while the agent's workspace has no live key.
func agentLiveKeyFirst(ctx context.Context, q pgxDB, postings []MoneyPosting, accounts map[string]heldAccount) error {
	var from []string // the agents each account Talyvor holds the money leaves is for ("" for the company or suspense)
	for _, p := range postings {
		switch h := accounts[p.AccountID]; {
		case p.AmountMinor >= 0:
		case h.purpose == MoneyCompany, h.purpose == MoneyAgent, h.purpose == MoneyPot, h.purpose == MoneySuspense:
			from = append(from, h.agent)
		}
	}
	judged := map[string]bool{}
	for _, p := range postings {
		h := accounts[p.AccountID]
		if p.AmountMinor <= 0 || h.agent == "" || h.purpose == MoneyChain || judged[h.workspace] {
			continue
		}
		for _, agent := range from {
			if agent == h.agent {
				continue
			}
			if err := liveKeyFirst(ctx, q, h.workspace, FundingLive); err != nil {
				return err
			}
			judged[h.workspace] = true
			break
		}
	}
	return nil
}

// keylessAgentHold answers where live money paid from outside to accountID lands (B71.3): accountID itself, unless it is
// an agent's (not its crypto wallet's) in a workspace with no live key, when held is true and to is the company account
// in its currency — the one above it first — or, with none open, the workspace's suspense account.
func (s *DualTokenStore) keylessAgentHold(ctx context.Context, accountID, funding string) (to string, held bool, err error) {
	if funding != FundingLive {
		return accountID, false, nil
	}
	var ws, currency, company string
	var agent bool
	err = s.pool.QueryRow(ctx, `SELECT a.workspace_id, a.currency, a.agent_id IS NOT NULL AND a.purpose <> 'chain',
		COALESCE((SELECT c.id FROM money_accounts c WHERE c.workspace_id = a.workspace_id AND c.currency = a.currency
			AND c.purpose = 'company' AND c.status = 'open' ORDER BY COALESCE(c.id = a.parent_account_id, false) DESC, c.created_at LIMIT 1), '')
		FROM money_accounts a WHERE a.id = $1`, accountID).Scan(&ws, &currency, &agent, &company)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !agent) {
		return accountID, false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("economy: live money: %w", err)
	}
	if err := liveKeyFirst(ctx, s.pool, ws, FundingLive); err == nil {
		return accountID, false, nil
	} else if !errors.Is(err, ErrKeyBeforeLivePayment) {
		return "", false, err
	}
	if company == "" {
		if company, err = s.suspenseAccount(ctx, ws, currency); err != nil {
			return "", false, err
		}
	}
	return company, true, nil
}
