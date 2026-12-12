package economy

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/screening"
)

// account_details.go — B30.14: ACCOUNT DETAILS OTHERS CAN PAY INTO.
//
// A company's account in GBP, EUR or USD has details at the account partner that holds it: a sort code and account
// number for pounds, an IBAN and BIC for euros, a routing and account number for dollars. An agent's account has none
// of its own: a payer pays its company's details and quotes the agent account's payment reference (migration 0241),
// and ReceivePayment puts the money in the agent's account. Details the Test partner made up reach no bank, so an
// answer from it says TEST and carries none of them (B49.1).
//
// Reading details is the first use of account_details, class RED: a frozen workspace, or one that has not accepted
// the capability's terms, is shown none. Money arriving is payments_in, class RED, asked by PostMoney.

// The modes of account details.
const (
	DetailsTest = "TEST" // made up by the Test partner: they reach no bank
	DetailsLive = "LIVE"
)

// ErrNoAccountDetails: the account partner gave no details for the account.
var ErrNoAccountDetails = errors.New("economy: the account partner gave no details for this account")

// CurrencyAccountDetails is what someone needs to pay into a company's or an agent's account: the company account's
// details, and for an agent's account the payment reference to quote with them.
type CurrencyAccountDetails struct {
	AccountID string `json:"account_id"`
	partners.AccountDetails
	PaymentReference string `json:"payment_reference,omitempty"` // an agent's: quoted with the details, it routes the money to the agent
	Mode             string `json:"mode"`                        // TEST or LIVE
	Label            string `json:"label,omitempty"`             // B56.7: live or sandbox
}

// CurrencyAccountDetails is what a payer needs to pay into workspaceID's account accountID — with agentID, only if
// it is that agent's.
func (s *DualTokenStore) CurrencyAccountDetails(ctx context.Context, workspaceID, agentID, accountID string) (CurrencyAccountDetails, error) {
	d := CurrencyAccountDetails{AccountID: accountID}
	var status, ref, currency string
	err := s.pool.QueryRow(ctx, `SELECT a.status, COALESCE(a.payment_reference, ''), c.partner_account_ref, c.currency
		FROM money_accounts a JOIN money_accounts c ON c.id = COALESCE(a.parent_account_id, a.id)
		WHERE a.id = $1 AND a.workspace_id = $2 AND a.purpose IN ('company', 'agent') AND ($3 = '' OR a.agent_id = $3)`,
		accountID, workspaceID, agentID).Scan(&status, &d.PaymentReference, &ref, &currency)
	if errors.Is(err, pgx.ErrNoRows) {
		return CurrencyAccountDetails{}, ErrMoneyAccountNotFound
	}
	if err != nil {
		return CurrencyAccountDetails{}, fmt.Errorf("economy: account details: %w", err)
	}
	if status != MoneyOpen {
		return CurrencyAccountDetails{}, fmt.Errorf("%w: %s is %s", ErrMoneyAccountNotOpen, accountID, status)
	}
	c, _ := CapabilityByKey(CapabilityAccountDetails)
	if err := refuseFrozen(ctx, s.pool, workspaceID, c); err != nil {
		return CurrencyAccountDetails{}, err
	}
	if err := refuseUnaccepted(ctx, s.pool, workspaceID, c); err != nil {
		return CurrencyAccountDetails{}, err
	}
	if err := refuseUnconfirmed(ctx, s.pool, workspaceID, c); err != nil { // B61.52
		return CurrencyAccountDetails{}, err
	}
	if s.accountPartners == nil {
		return CurrencyAccountDetails{}, fmt.Errorf("%w: no account partner is set", ErrNoAccountDetails)
	}
	p, err := s.accountPartners.Account(ctx, CapabilityAccountDetails)
	if err != nil {
		return CurrencyAccountDetails{}, fmt.Errorf("economy: account details: %w", err)
	}
	if p.Name() == "test" {
		// The Test partner's details reach no bank: show none rather than made-up ones (B49.1).
		d.Currency, d.Mode = currency, DetailsTest
		d.Label = s.objectLabel(ctx, workspaceID, CapabilityAccountDetails, d.Mode)
		return d, nil
	}
	details, err := p.AccountDetails(ctx, ref)
	if err != nil {
		return CurrencyAccountDetails{}, fmt.Errorf("%w: %v", ErrNoAccountDetails, err)
	}
	d.AccountDetails = details
	d.Mode = DetailsLive
	d.Label = s.objectLabel(ctx, workspaceID, CapabilityAccountDetails, d.Mode)
	return d, nil
}

// InboundPayment is money a payer sent to a company account's details, as the account partner reports it.
type InboundPayment struct {
	PartnerAccountRef string `json:"partner_account_ref"` // the partner's reference for the account it arrived in
	PartnerRef        string `json:"partner_ref"`         // the partner's reference for the payment: it posts once
	Payer             string `json:"payer"`
	Reference         string `json:"reference"` // what the payer quoted: an agent's payment reference in it routes the money
	AmountMinor       int64  `json:"amount_minor"`
	Currency          string `json:"currency"`
	Funding           string `json:"funding"` // test ("" too) or live
	Partner           string `json:"-"`       // the money-layer partner whose webhook reported it: it pays only into its own accounts
}

// ErrTestMoney: test money asked for in an amount, or with a key, it cannot have.
var ErrTestMoney = errors.New("economy: invalid amount to add")

// AddTestMoney is B17.255: the owner puts amountMinor of test money into workspaceID's company account accountID, so
// a preview can pay out of it. It is a payment in from the Test partner through ReceivePayment — screened, asked of
// payments_in, posted once per key and funding test, so it never counts as real money.
func (s *DualTokenStore) AddTestMoney(ctx context.Context, workspaceID, accountID string, amountMinor int64, key string) (MoneyEntry, error) {
	if amountMinor <= 0 || strings.TrimSpace(key) == "" {
		return MoneyEntry{}, fmt.Errorf("%w: it needs a positive amount_minor and an idempotency_key", ErrTestMoney)
	}
	var ref, currency string
	err := s.pool.QueryRow(ctx, `SELECT partner_account_ref, currency FROM money_accounts
		WHERE id = $1 AND workspace_id = $2 AND purpose = 'company' AND status = 'open'`, accountID, workspaceID).Scan(&ref, &currency)
	if errors.Is(err, pgx.ErrNoRows) {
		return MoneyEntry{}, fmt.Errorf("%w: no open company account %s in this workspace", ErrMoneyAccountNotFound, accountID)
	}
	if err != nil {
		return MoneyEntry{}, fmt.Errorf("economy: add money: %w", err)
	}
	return s.ReceivePayment(ctx, InboundPayment{PartnerAccountRef: ref, PartnerRef: "test_money:" + accountID + ":" + key,
		Payer: "Talyvor", Reference: "Money added", AmountMinor: amountMinor, Currency: currency, Funding: FundingTest})
}

// paymentReference is an agent account's payment reference, found in what a payer quoted once it is upper-cased and
// stripped of everything but letters and digits.
var paymentReference = regexp.MustCompile(`TLV[0-9A-F]{12}`)

// ReceivePayment posts money that arrived at a company account's details: into the open or frozen agent account
// under it whose payment reference the payer quoted, or else into the company account. Money that arrived at an
// agent's wallet (B46.4) goes into the wallet. Money they do not match — a quoted agent payment reference that names
// no open or frozen agent account, or details whose account is closed — goes to the workspace's suspense account in
// its currency (B30.15). It is one entry from the partner account that mirrors the company's, screened against the
// payer first (B30.6), and the partner's reference for the payment is its idempotency key, so a payment reported
// twice posts once. Money in still lands on a frozen account (B30.24).
func (s *DualTokenStore) ReceivePayment(ctx context.Context, in InboundPayment) (MoneyEntry, error) {
	switch {
	case in.PartnerAccountRef == "" || in.PartnerRef == "":
		return MoneyEntry{}, errors.New("economy: a payment in names the partner's account and its own reference")
	case in.AmountMinor <= 0:
		return MoneyEntry{}, fmt.Errorf("economy: a payment in brings money, not %d", in.AmountMinor)
	}
	if in.Funding == "" {
		in.Funding = FundingTest
	}
	var ws, companyID, purpose, status, currency, partnerID string
	err := s.pool.QueryRow(ctx, `SELECT c.workspace_id, c.id, c.purpose, c.status, c.currency, p.id FROM money_accounts c
		JOIN money_accounts p ON p.workspace_id = c.workspace_id AND p.partner_account_ref = c.partner_account_ref AND p.purpose = 'partner'
		WHERE c.partner_account_ref = $1 AND c.purpose IN ('company', 'agent')
		  AND ($2 = '' OR p.name = $2 OR ($2 = $3 AND p.name = 'test'))
		ORDER BY c.status = 'closed', c.status = 'open' DESC LIMIT 1`, in.PartnerAccountRef, in.Partner, money.SandboxName).Scan(&ws, &companyID, &purpose, &status, &currency, &partnerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return MoneyEntry{}, fmt.Errorf("%w: no company account is at the partner's %s", ErrMoneyAccountNotFound, in.PartnerAccountRef)
	}
	if err != nil {
		return MoneyEntry{}, fmt.Errorf("economy: receive payment: %w", err)
	}
	if in.Currency = strings.ToUpper(strings.TrimSpace(in.Currency)); in.Currency != currency {
		return MoneyEntry{}, fmt.Errorf("economy: the account at the partner's %s holds %s, not %q", in.PartnerAccountRef, currency, in.Currency)
	}
	to, matched := companyID, status != MoneyClosed
	quoted := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToUpper(r)
		}
		return -1
	}, in.Reference)
	if ref := paymentReference.FindString(quoted); ref != "" && matched && purpose == MoneyCompany {
		var agentAccount string
		err := s.pool.QueryRow(ctx, `SELECT id FROM money_accounts WHERE parent_account_id = $1 AND payment_reference = $2 AND status <> 'closed'`,
			companyID, ref).Scan(&agentAccount)
		switch {
		case err == nil:
			to = agentAccount
		case errors.Is(err, pgx.ErrNoRows):
			matched = false
		default:
			return MoneyEntry{}, fmt.Errorf("economy: receive payment: %w", err)
		}
	}
	if matched { // B71.3: live money for an agent whose workspace has no live key lands in its company account
		if to, _, err = s.keylessAgentHold(ctx, to, in.Funding); err != nil {
			return MoneyEntry{}, err
		}
	}
	if !matched {
		if to, err = s.suspenseAccount(ctx, ws, currency); err != nil {
			return MoneyEntry{}, err
		}
	}
	// B48.8: a ramp delivering a top-up's USDC posts as the top-up, once, under this deposit's key.
	var e MoneyEntry
	delivered := false
	if matched {
		e, delivered, err = s.deliverWalletMove(ctx, ws, to, in)
	}
	if !delivered && err == nil {
		e, err = s.PostMoney(ctx, MoneyEntry{WorkspaceID: ws, Capability: CapabilityPaymentsIn, Kind: "payment_in",
			IdempotencyKey: "payment_in:" + in.PartnerRef, Funding: in.Funding, Memo: in.Reference, Counterparty: in.Payer, PartnerRef: in.PartnerRef,
			Postings: []MoneyPosting{
				{AccountID: partnerID, AmountMinor: -in.AmountMinor, Currency: in.Currency},
				{AccountID: to, AmountMinor: in.AmountMinor, Currency: in.Currency},
			}, quarantine: true})
	}
	if errors.Is(err, ErrIdempotencyKeyReused) { // a top-up's confirm posted this deposit as its delivery first
		if first, rerr := readMoneyEntry(ctx, s.pool, `e.workspace_id = $1 AND e.idempotency_key = $2 AND e.kind LIKE 'wallet\_%'`, ws,
			"payment_in:"+in.PartnerRef); rerr == nil && first.ID != "" {
			return first, nil
		}
	}
	if r := (*screening.Refusal)(nil); errors.As(err, &r) && r.Case.Status == screening.CaseHeld { // B48.7
		return MoneyEntry{WorkspaceID: ws}, s.quarantineDeposit(ctx, ws, r, in)
	}
	return e, err
}
