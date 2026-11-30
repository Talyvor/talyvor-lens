package economy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/partners"
)

// money_bank_topups.go — B30.26: TOP UP CREDITS BY A PAYMENT FROM YOUR OWN BANK.
//
// The owner asks for credits paid by bank (StartBankTopUp): they are priced at list as B30.25 prices them, rounded
// down, and the account partner's pay-by-bank route (capability pay_by_bank, AMBER) answers where the payer authorises
// the payment in their own bank. Nothing is credited then. The partner's signed webhook that the payment settled
// (POST /v1/money/webhooks/{partner}, a transfer notification) credits it, once (SettleBankTopUp): one money entry
// (kind bank_topup: the partner's account → Talyvor's revenue account) and one lxc_ledger purchase row naming it, in
// the transaction that marks the top-up completed. A failed, cancelled or returned payment marks it failed and lands
// nothing; a settled notice that does not confirm the top-up's amount and currency lands nothing, leaves it pending and
// flags it for an operator. Live money is asked of pay_by_bank first, so it is refused until a partner is cleared for it.

// ErrBankTopUpNotFound: no top-up by that id is the workspace's.
var ErrBankTopUpNotFound = errors.New("economy: no such top-up")

// The states of a top-up by bank.
const (
	BankTopUpPending   = "pending"   // waiting for the payer to authorise it, or for the partner to settle it
	BankTopUpCompleted = "completed" // settled, and the credits landed
	BankTopUpFailed    = "failed"    // failed, cancelled or returned: nothing landed
)

// BankTopUp is credits paid for by a payment from the customer's own bank.
type BankTopUp struct {
	ID             string     `json:"id"`
	WorkspaceID    string     `json:"-"`
	IdempotencyKey string     `json:"idempotency_key"`
	AccountID      string     `json:"account_id"` // the company account it is paid to at the partner
	AmountMinor    int64      `json:"amount_minor"`
	Currency       string     `json:"currency"`
	Funding        string     `json:"funding"`
	CreditsULXC    int64      `json:"credits_ulxc"` // what lands once it settles
	Partner        string     `json:"partner"`
	PartnerRef     string     `json:"partner_ref"`
	AuthoriseURL   string     `json:"authorise_url"` // where the payer authorises it in their bank
	Status         string     `json:"status"`
	Detail         string     `json:"detail,omitempty"`
	EntryID        string     `json:"entry_id,omitempty"` // the money entry it settled as
	CreatedAt      time.Time  `json:"created_at"`
	SettledAt      *time.Time `json:"settled_at,omitempty"`
	FlaggedAt      *time.Time `json:"flagged_at,omitempty"` // a settled notice did not confirm the amount: an operator case
}

const bankTopUpCols = `id, workspace_id, idempotency_key, account_id, amount_minor, currency, funding, credits_ulxc, partner, partner_ref,
	authorise_url, status, detail, COALESCE(money_entry_id, ''), created_at, settled_at, flagged_at`

func scanBankTopUp(row pgx.Row) (BankTopUp, error) {
	var t BankTopUp
	err := row.Scan(&t.ID, &t.WorkspaceID, &t.IdempotencyKey, &t.AccountID, &t.AmountMinor, &t.Currency, &t.Funding, &t.CreditsULXC,
		&t.Partner, &t.PartnerRef, &t.AuthoriseURL, &t.Status, &t.Detail, &t.EntryID, &t.CreatedAt, &t.SettledAt, &t.FlaggedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrBankTopUpNotFound
	}
	if err != nil {
		return t, fmt.Errorf("economy: top-up by bank: %w", err)
	}
	return t, nil
}

// StartBankTopUp asks the account partner for a payment of in.AmountMinor of in.Currency from the payer's own bank
// into the company's account, for the credits it buys at list. by is who asked. The same idempotency key again answers
// the top-up it first started; for another amount or currency it is ErrIdempotencyKeyReused.
func (s *DualTokenStore) StartBankTopUp(ctx context.Context, workspaceID, by string, in BankTopUp) (BankTopUp, error) {
	t := in
	t.Currency = strings.ToUpper(strings.TrimSpace(t.Currency))
	t.IdempotencyKey = strings.TrimSpace(t.IdempotencyKey)
	if t.Funding == "" {
		t.Funding = FundingTest
	}
	switch {
	case t.Currency != CurrencyGBP && t.Currency != CurrencyEUR && t.Currency != CurrencyUSD:
		return BankTopUp{}, fmt.Errorf("%w: a bank pays in GBP, EUR or USD, not %q", ErrCreditPurchase, t.Currency)
	case t.AmountMinor <= 0 || t.AmountMinor > math.MaxInt64/100_000:
		return BankTopUp{}, fmt.Errorf("%w: amount_minor is a positive number of pence or cents", ErrCreditPurchase)
	case t.Funding != FundingTest && t.Funding != FundingLive:
		return BankTopUp{}, fmt.Errorf("%w: funding is test or live, not %q", ErrCreditPurchase, t.Funding)
	case t.IdempotencyKey == "":
		return BankTopUp{}, fmt.Errorf("%w: a top-up needs an idempotency_key", ErrCreditPurchase)
	case s.accountPartners == nil:
		return BankTopUp{}, fmt.Errorf("%w: no account partner is set", ErrAccountNotOpened)
	}
	// The same key again is the top-up it started; for another amount it buys nothing.
	first, err := scanBankTopUp(s.pool.QueryRow(ctx, `SELECT `+bankTopUpCols+` FROM money_bank_topups
		WHERE workspace_id = $1 AND idempotency_key = $2`, workspaceID, t.IdempotencyKey))
	if err == nil {
		if first.AmountMinor != t.AmountMinor || first.Currency != t.Currency || first.Funding != t.Funding {
			return BankTopUp{}, fmt.Errorf("%w: %q started a top-up of %s", ErrIdempotencyKeyReused, t.IdempotencyKey,
				minorString(first.AmountMinor, first.Currency))
		}
		return first, nil
	}
	if !errors.Is(err, ErrBankTopUpNotFound) {
		return BankTopUp{}, err
	}
	// Refused before the payer is sent to their bank, as the settled payment would be: a frozen workspace, terms not
	// accepted, an account that has not confirmed who it is, live money before pay_by_bank is cleared.
	c, _ := CapabilityByKey(CapabilityPayByBank)
	if err := refuseFrozen(ctx, s.pool, workspaceID, c); err != nil {
		return BankTopUp{}, err
	}
	if err := refuseUnaccepted(ctx, s.pool, workspaceID, c); err != nil {
		return BankTopUp{}, err
	}
	if err := refuseUnconfirmed(ctx, s.pool, workspaceID, c); err != nil {
		return BankTopUp{}, err
	}
	if t.Funding == FundingLive {
		refusal, err := capabilityLive(ctx, s.pool, workspaceID, c)
		if err != nil {
			return BankTopUp{}, err
		}
		if refusal != nil {
			return BankTopUp{}, refusal
		}
	}
	var accountRef string
	err = s.pool.QueryRow(ctx, `SELECT id, partner_account_ref FROM money_accounts WHERE workspace_id = $1 AND currency = $2
		AND purpose = 'company' AND agent_id IS NULL AND status = 'open' AND partner_account_ref <> '' ORDER BY created_at LIMIT 1`,
		workspaceID, t.Currency).Scan(&t.AccountID, &accountRef)
	if errors.Is(err, pgx.ErrNoRows) {
		return BankTopUp{}, fmt.Errorf("%w: the company has no open %s account to be paid into", ErrMoneyAccountNotFound, t.Currency)
	}
	if err != nil {
		return BankTopUp{}, fmt.Errorf("economy: top-up by bank: %w", err)
	}
	if t.CreditsULXC, err = s.priceCredits(ctx, workspaceID, "bank_topup:"+workspaceID+":"+t.IdempotencyKey, t.AmountMinor, t.Currency); err != nil {
		return BankTopUp{}, err
	}
	partner, err := s.accountPartners.Account(ctx, CapabilityPayByBank)
	if err != nil {
		return BankTopUp{}, fmt.Errorf("economy: top-up by bank: %w", err)
	}
	payer := s.topUpPayer(ctx, workspaceID)
	// The partner's id holds the workspace and the key; the partner answers a retry as it answered the first call.
	pbb, err := partner.PayByBank(partners.WithWorkspace(ctx, workspaceID), partners.PayByBankRequest{
		ID: "bank_topup:" + workspaceID + ":" + t.IdempotencyKey, AccountRef: accountRef,
		Amount: partners.Money{Minor: t.AmountMinor, Currency: t.Currency}, Payer: payer})
	switch {
	case errors.Is(err, partners.ErrIDReused):
		return BankTopUp{}, fmt.Errorf("%w: %v", ErrIdempotencyKeyReused, err)
	case errors.Is(err, partners.ErrInvalid):
		return BankTopUp{}, fmt.Errorf("%w: %v", ErrCreditPurchase, err)
	case err != nil:
		return BankTopUp{}, fmt.Errorf("economy: top-up by bank: %w", err)
	}
	t.Partner, t.PartnerRef, t.AuthoriseURL = partner.Name(), pbb.Ref, pbb.AuthoriseURL
	t.Status, t.Detail = BankTopUpPending, ""
	if pbb.Status == partners.StatusFailed { // refused at once: nothing will settle
		t.Status, t.Detail = BankTopUpFailed, pbb.Detail
	}
	// Two starts with one key race here: the second waits for the first's row, and answers it.
	if _, err := s.pool.Exec(ctx, `INSERT INTO money_bank_topups (id, workspace_id, idempotency_key, account_id, amount_minor, currency,
			funding, credits_ulxc, partner, partner_ref, authorise_url, status, detail, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14) ON CONFLICT (workspace_id, idempotency_key) DO NOTHING`,
		"btu_"+uuid.NewString(), workspaceID, t.IdempotencyKey, t.AccountID, t.AmountMinor, t.Currency, t.Funding, t.CreditsULXC,
		t.Partner, t.PartnerRef, t.AuthoriseURL, t.Status, t.Detail, by); err != nil {
		return BankTopUp{}, fmt.Errorf("economy: top-up by bank: %w", err)
	}
	started, err := scanBankTopUp(s.pool.QueryRow(ctx, `SELECT `+bankTopUpCols+` FROM money_bank_topups
		WHERE workspace_id = $1 AND idempotency_key = $2`, workspaceID, t.IdempotencyKey))
	if err != nil {
		return BankTopUp{}, err
	}
	if started.AmountMinor != t.AmountMinor || started.Currency != t.Currency || started.Funding != t.Funding {
		return BankTopUp{}, fmt.Errorf("%w: %q started a top-up of %s", ErrIdempotencyKeyReused, t.IdempotencyKey,
			minorString(started.AmountMinor, started.Currency))
	}
	return started, nil
}

// topUpPayer is who pays a top-up from their own bank: the workspace, by its name.
func (s *DualTokenStore) topUpPayer(ctx context.Context, workspaceID string) string {
	var name string
	_ = s.pool.QueryRow(ctx, `SELECT name FROM workspaces WHERE id = $1`, workspaceID).Scan(&name)
	if name = strings.TrimSpace(name); name == "" {
		return "the account holder"
	}
	return name
}

// BankTopUpByID is workspaceID's top-up by bank id: where it stands, for the payer back from their bank.
func (s *DualTokenStore) BankTopUpByID(ctx context.Context, workspaceID, id string) (BankTopUp, error) {
	return scanBankTopUp(s.pool.QueryRow(ctx, `SELECT `+bankTopUpCols+` FROM money_bank_topups WHERE workspace_id = $1 AND id = $2`,
		workspaceID, id))
}

// SettleBankTopUp moves the top-up partner knows as e.PartnerRef to where its webhook says the payment stands: completed
// credits it, once; failed or returned before that marks it failed and lands nothing. A top-up that has already ended
// stays as it ended, however often it is told. money.ErrNotFound when no top-up is that partner's payment.
func (s *DualTokenStore) SettleBankTopUp(ctx context.Context, partner string, e money.Event) (BankTopUp, error) {
	// The Test account partner's payments are the sandbox's (money.SandboxName) on the webhook, as payments in are.
	t, err := scanBankTopUp(s.pool.QueryRow(ctx, `SELECT `+bankTopUpCols+` FROM money_bank_topups WHERE partner_ref = $1
		AND (partner = $2 OR ($2 = $3 AND partner = 'test'))`, e.PartnerRef, partner, money.SandboxName))
	if errors.Is(err, ErrBankTopUpNotFound) {
		return t, fmt.Errorf("%w: no top-up is %s's payment %s", money.ErrNotFound, partner, e.PartnerRef)
	}
	if err != nil || t.Status != BankTopUpPending {
		return t, err
	}
	switch e.Status {
	case money.StatusFailed, money.StatusReturned:
		detail := strings.TrimSpace(e.Detail)
		if detail == "" {
			detail = "the bank did not pay it"
		}
		return scanBankTopUp(s.pool.QueryRow(ctx, `UPDATE money_bank_topups SET status = 'failed', detail = $2, settled_at = now()
			WHERE id = $1 AND status = 'pending' RETURNING `+bankTopUpCols, t.ID, detail))
	case money.StatusCompleted:
	default:
		return t, fmt.Errorf("economy: a top-up by bank settles completed, failed or returned, not %q", e.Status)
	}
	// Money in is confirmed: only what the partner says arrived is credited. A notice with no amount or currency, or
	// another one, is not this top-up's payment: it stays pending, flagged for an operator.
	if e.Amount.Minor != t.AmountMinor || !strings.EqualFold(strings.TrimSpace(e.Amount.Asset), t.Currency) {
		settled := fmt.Sprintf("%d %q", e.Amount.Minor, e.Amount.Asset)
		if e.Amount.Minor == 0 && strings.TrimSpace(e.Amount.Asset) == "" {
			settled = "no amount"
		}
		cause := fmt.Errorf("%w: %s's payment %s settled %s, and the top-up was for %s", ErrPaymentNotPosted, partner, e.PartnerRef,
			settled, minorString(t.AmountMinor, t.Currency))
		flagged, err := scanBankTopUp(s.pool.QueryRow(ctx, `UPDATE money_bank_topups SET detail = $2, flagged_at = COALESCE(flagged_at, now())
			WHERE id = $1 AND status = 'pending' RETURNING `+bankTopUpCols, t.ID, "the bank's payment has not been confirmed for this amount yet"))
		if err != nil && !errors.Is(err, ErrBankTopUpNotFound) {
			return t, err
		}
		if err == nil {
			t = flagged
		}
		slog.Error("economy: a top-up by bank was settled without its amount: an operator case", "workspace_id", t.WorkspaceID,
			"topup_id", t.ID, "partner", partner, "partner_ref", e.PartnerRef, "cause", cause)
		return t, cause
	}
	payer := s.topUpPayer(ctx, t.WorkspaceID)
	var partnerAccount string
	err = s.pool.QueryRow(ctx, `SELECT p.id FROM money_accounts c JOIN money_accounts p ON p.workspace_id = c.workspace_id
		AND p.partner_account_ref = c.partner_account_ref AND p.purpose = 'partner' WHERE c.id = $1 LIMIT 1`, t.AccountID).Scan(&partnerAccount)
	if err != nil {
		return t, fmt.Errorf("economy: settle top-up by bank: the partner's account for %s: %w", t.AccountID, err)
	}
	entry := MoneyEntry{WorkspaceID: t.WorkspaceID, Capability: CapabilityPayByBank, Kind: "bank_topup",
		IdempotencyKey: "bank_topup:" + t.Partner + ":" + t.PartnerRef, Funding: t.Funding, Memo: "credits", Counterparty: payer,
		PartnerRef: t.PartnerRef}
	in := MoneyPosting{AccountID: partnerAccount, AmountMinor: -t.AmountMinor, Currency: t.Currency}
	screener, err := s.screenFirst(ctx, entry, in) // money in through a partner, screened before its transaction (B50.54)
	if err != nil {
		return t, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return t, fmt.Errorf("economy: settle top-up by bank: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Held while it is credited: two webhooks for one payment take turns, and the second finds it completed.
	if t, err = scanBankTopUp(tx.QueryRow(ctx, `SELECT `+bankTopUpCols+` FROM money_bank_topups WHERE id = $1 FOR UPDATE`, t.ID)); err != nil {
		return t, err
	}
	if t.Status != BankTopUpPending {
		return t, nil
	}
	revenue, err := routeAccount(ctx, tx, t.WorkspaceID, t.Currency, MoneyRevenue, "", "Talyvor fees")
	if err != nil {
		return t, err
	}
	entry.Postings = []MoneyPosting{in, {AccountID: revenue, AmountMinor: t.AmountMinor, Currency: t.Currency}}
	posted, err := postMoneyTx(ctx, tx, entry, screener)
	if err != nil {
		return t, err
	}
	if _, err := s.CreditLXCTx(ctx, tx, t.WorkspaceID, t.CreditsULXC, "paid from your own bank",
		map[string]interface{}{"funding": t.Funding, "money_entry_id": posted.ID, "amount_minor": t.AmountMinor, "currency": t.Currency,
			"bank_topup_id": t.ID}); err != nil {
		return t, err
	}
	if t, err = scanBankTopUp(tx.QueryRow(ctx, `UPDATE money_bank_topups SET status = 'completed', detail = '', money_entry_id = $2,
		settled_at = now() WHERE id = $1 RETURNING `+bankTopUpCols, t.ID, posted.ID)); err != nil {
		return t, err
	}
	if err := tx.Commit(ctx); err != nil {
		return t, fmt.Errorf("economy: settle top-up by bank: %w", err)
	}
	s.monitorMoved(ctx, posted)
	return t, nil
}
