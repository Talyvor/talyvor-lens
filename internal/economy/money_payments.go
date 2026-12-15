package economy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/screening"
)

// money_payments.go — B30.17: SEND MONEY TO PEOPLE AND COMPANIES OUTSIDE TALYVOR.
//
// A payment out pays a saved payee (B30.16) from the company's account in one currency or from one of its agents'
// sub-accounts, through the money layer's Transfers (B46.8, money_payments_layer.go) — the sandbox, on the Test
// partner, until payments_out (RED) is cleared and a partner is switched on. From an agent's
// account it is judged by the agent's rules as spending, at what it is worth in LXC at the conversion partner's rate:
// its limits per payment, hour, day, week and month, its payee lists and caps, and its approval amount — a payment
// above that files an approval and moves nothing until the owner approves it and the agent asks again. Then it is
// screened (B30.6), its money held, and it is sent.
//
// Its states are pending (held, not yet with the partner), sent (the partner has it), completed (the money went:
// hold → partner), failed (it never went: hold → back to the account) and returned (it went, then came back:
// partner → back to the account). Every movement is a money entry under a key derived from the payment, so a retry
// moves nothing twice. A payment's later states are read from the partner when it is read (RefreshOutsidePayment).

var (
	// ErrOutsidePayment: a payment out without a payee, a positive amount in GBP, EUR, USD or USDC, or an idempotency key.
	ErrOutsidePayment = errors.New("economy: invalid payment")
	// ErrOutsidePaymentNotFound: no such payment out in this workspace, or not the agent's.
	ErrOutsidePaymentNotFound = errors.New("economy: no such payment")
)

// The states of a payment out.
const (
	PaymentPending   = "pending"
	PaymentSent      = "sent"
	PaymentCompleted = "completed"
	PaymentFailed    = "failed"
	PaymentReturned  = "returned"
)

// OutsidePayment is a payment out to a saved payee, and where it stands.
type OutsidePayment struct {
	ID             string    `json:"id"`
	WorkspaceID    string    `json:"workspace_id"`
	AccountID      string    `json:"account_id"`         // the account it is paid from
	AgentID        string    `json:"agent_id,omitempty"` // the agent whose account pays it
	PayeeID        string    `json:"payee_id"`
	PayeeName      string    `json:"payee_name"`
	AmountMinor    int64     `json:"amount_minor"`
	Currency       string    `json:"currency"`
	Funding        string    `json:"funding"`
	Reference      string    `json:"reference"`
	IdempotencyKey string    `json:"idempotency_key"`
	ValueULXC      int64     `json:"value_ulxc"` // what the agent's rules counted it as; 0 from the company's account
	Status         string    `json:"status"`
	Partner        string    `json:"partner,omitempty"`
	PartnerRef     string    `json:"partner_ref,omitempty"`
	Detail         string    `json:"detail,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	// B30.22: an international payment is made at a quote (QuoteInternational), and keeps its figures: the partner's
	// cost and Talyvor's fee, both in Currency and taken on top of AmountMinor; what arrives, in the payee's currency;
	// and the rate.
	QuoteID          string `json:"quote_id,omitempty"`
	PartnerCostMinor int64  `json:"partner_cost_minor,omitempty"`
	FeeMinor         int64  `json:"fee_minor,omitempty"`
	ArrivesMinor     int64  `json:"arrives_minor,omitempty"`
	ArrivesCurrency  string `json:"arrives_currency,omitempty"`
	Rate             string `json:"rate,omitempty"`
	// B30.147: the entry that took its money out once it completed — GET /v1/money/payments/{id}/entry reads it.
	EntryID string `json:"entry_id,omitempty"`
	// B41.201: the owner's answers to the scam check before a first payment (B41.13); nil when no check was asked.
	ScamCheck *ScamCheck `json:"scam_check,omitempty"`

	holdAccountID string
	quoteRef      string             // the partner's reference for the quote
	at            time.Time          // when the agent's rules judge it (B30.18: a standing order's run); zero means now
	signed        bool               // B54.33: a person's payment, made only with the signature its workspace needs
	assertion     *passkey.Assertion // that signature
	lensKey       bool               // B50.48: Lens pays it under a key of its own (lensPaymentKeyPrefixes)
	feeCap        *int64             // B17.564: the fee it was approved at (a payout batch's row), above which it is not paid
}

// ScamCheck is how the owner answered the two questions asked before a first payment to a payee (B41.13): told to pay
// urgently, and the bank details arrived by email or chat; ConfirmedAnyway is the second confirmation a yes needs.
type ScamCheck struct {
	ToldToPayUrgently bool `json:"told_to_pay_urgently"`
	DetailsByMessage  bool `json:"details_by_message"`
	ConfirmedAnyway   bool `json:"confirmed_anyway"`
}

// lensPaymentKeyPrefixes start the keys Lens pays its own payments under — a request's item, a standing order's tick, a
// payout batch's row, a mandate's pull — and its other money's. A caller's key may not start with one (B50.48): a
// payment under a request's key would leave the owner's approved payment refused as ErrIdempotencyKeyReused.
var lensPaymentKeyPrefixes = []string{"preq:", "schedule:", "payout:", "mandate_pull:", "payment_in:", "fx:", "card_", "money:"}

func lensPaymentKey(key string) bool {
	for _, prefix := range lensPaymentKeyPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// debit is what leaves the account: the amount, and an international payment's partner cost and fee.
func (p OutsidePayment) debit() int64 { return p.AmountMinor + p.PartnerCostMinor + p.FeeMinor }

func (p OutsidePayment) international() bool { return p.ArrivesCurrency != "" }

// allowance is the plan's monthly allowance p goes free under while it lasts (B61.58): international, or local for a
// payment in the account's own currency; none for USDC to an address.
func (p OutsidePayment) allowance() string {
	switch {
	case p.international():
		return AllowanceInternational
	case p.Currency == CurrencyUSDC:
		return ""
	}
	return AllowanceLocal
}

// takePaymentAllowance prices p's fee under the lock on workspace's payments of its kind (B61.58): free while the
// plan's allowance this month lasts, and kept as used; else a local payment's fee from its setting. An international
// payment is made at its quote's fee; a quote that now costs less than the plan asks — the free one it was priced
// with taken by another payment, or the plan changed — is refused, to be asked again.
func (s *DualTokenStore) takePaymentAllowance(ctx context.Context, tx pgx.Tx, p *OutsidePayment) error {
	allowance := p.allowance()
	if allowance == "" {
		return nil
	}
	if err := lockAllowance(ctx, tx, p.WorkspaceID, allowance); err != nil {
		return err
	}
	now := time.Now()
	fee, free, err := paymentFee(ctx, tx, p.WorkspaceID, allowance, p.Currency, now)
	switch {
	case err != nil:
		return err
	case allowance == AllowanceInternational && p.FeeMinor < fee:
		return fmt.Errorf("%w: quote %s was priced with a fee of %s, and the plan's free international payments this month now make it %s. Ask for a new one",
			ErrQuote, p.QuoteID, minorString(p.FeeMinor, p.Currency), minorString(fee, p.Currency))
	case allowance == AllowanceInternational:
		fee, free = p.FeeMinor, free && p.FeeMinor == 0
	case p.feeCap != nil && fee > *p.feeCap:
		return fmt.Errorf("%w: this payment was approved with a fee of %s, and the plan's free payments this month, taken since, now make it %s. Upload it again",
			ErrOutsidePayment, minorString(*p.feeCap, p.Currency), minorString(fee, p.Currency))
	}
	p.FeeMinor = fee
	if !free {
		return nil
	}
	return useAllowance(ctx, tx, p.WorkspaceID, allowance, p.ID, p.Currency, 1, now)
}

// viaStablecoin is whether p is USDC from the company's account, made at the stablecoin partner (B30.33).
func (p OutsidePayment) viaStablecoin() bool { return p.Currency == CurrencyUSDC && p.AgentID == "" }

// normalise trims and checks what a payment or a quote is asked for; withKey, the idempotency key too.
func (in *OutsidePayment) normalise(withKey bool) error {
	in.Currency = strings.ToUpper(strings.TrimSpace(in.Currency))
	in.Reference = strings.Join(strings.Fields(in.Reference), " ")
	in.IdempotencyKey = strings.TrimSpace(in.IdempotencyKey)
	in.QuoteID = strings.TrimSpace(in.QuoteID)
	if in.Funding == "" {
		in.Funding = FundingTest
	}
	bad := func(msg string) error { return fmt.Errorf("%w: %s", ErrOutsidePayment, msg) }
	switch {
	case in.PayeeID == "":
		return bad("a payment names its payee (payee_id): save one at /v1/money/payees first")
	case in.Currency != CurrencyGBP && in.Currency != CurrencyEUR && in.Currency != CurrencyUSD && in.Currency != CurrencyUSDC:
		return bad(fmt.Sprintf("a payment is in GBP, EUR, USD or USDC, not %q", in.Currency))
	case in.AmountMinor <= 0:
		return bad("a payment's amount_minor is a positive number of pence, cents or millionths of a USDC")
	case in.Funding != FundingTest && in.Funding != FundingLive:
		return bad(fmt.Sprintf("funding is test or live, not %q", in.Funding))
	case withKey && (in.IdempotencyKey == "" || len(in.IdempotencyKey) > 200):
		return bad("a payment carries an idempotency key (the Idempotency-Key header, or idempotency_key), up to 200 characters")
	case withKey && !in.lensKey && lensPaymentKey(in.IdempotencyKey):
		return bad(fmt.Sprintf("an idempotency key may not start with %q: Lens pays its own payments under those", lensPaymentKeyPrefixes))
	case len(in.Reference) > 140:
		return bad("a payment's reference is up to 140 characters")
	}
	return nil
}

// key is the idempotency key of the payment's money entry for step: the hold, the failure or the return. The entry
// that moves the money out takes the screening key, so its screening is the payment's own. Each step's prefix is its
// own, so no caller's key makes one payment's entry another's.
func (p OutsidePayment) key(step string) string {
	return "payment_out_" + step + ":" + p.IdempotencyKey
}

// paymentOutFingerprint is what an agent's payment p to payeeID is bound to its approval by: the agent, the account, the
// payee, the amount, the currency, the funding and the reference.
func paymentOutFingerprint(p OutsidePayment, payeeID string) string {
	fp := sha256.Sum256([]byte("payment_out\x00" + p.AgentID + "\x00" + p.AccountID + "\x00" + payeeID + "\x00" +
		strconv.FormatInt(p.AmountMinor, 10) + "\x00" + p.Currency + "\x00" + p.Funding + "\x00" + p.Reference))
	return hex.EncodeToString(fp[:])
}

// paymentOutMemo is how the approval of an agent's payment p to payeeName reads it.
func paymentOutMemo(p OutsidePayment, payeeName string) string {
	return strings.TrimSuffix(Money(p.AmountMinor, p.Currency)+" to "+payeeName+" ("+p.Funding+" money) — "+p.Reference, " — ")
}

func (p OutsidePayment) screenKey() string { return "payment_out:" + p.IdempotencyKey }

func (p OutsidePayment) same(q OutsidePayment) bool {
	return p.PayeeID == q.PayeeID && p.AmountMinor == q.AmountMinor && p.Currency == q.Currency && p.Funding == q.Funding &&
		p.Reference == q.Reference && (q.AccountID == "" || p.AccountID == q.AccountID) && (q.AgentID == "" || p.AgentID == q.AgentID) &&
		p.QuoteID == q.QuoteID && (q.ScamCheck == nil || p.ScamCheck != nil && *p.ScamCheck == *q.ScamCheck)
}

// minorString is minor units as a decimal amount with the currency: "GBP 12.34".
func minorString(minor int64, currency string) string {
	d := MoneyCurrencies[currency]
	s := fmt.Sprintf("%0*d", d+1, minor)
	return currency + " " + s[:len(s)-d] + "." + s[len(s)-d:]
}

// outsidePaymentCols ends with the payment's entry (B30.147): the one posted under its screenKey when it completed.
const outsidePaymentCols = `id, workspace_id, account_id, hold_account_id, agent_id, payee_id, payee_name, amount_minor, currency, funding,
	reference, idempotency_key, value_ulxc, status, partner, partner_ref, detail, created_at, updated_at,
	quote_id, quote_ref, partner_cost_minor, fee_minor, arrives_minor, arrives_currency, rate, scam_check,
	COALESCE((SELECT e.id FROM money_entries e WHERE e.workspace_id = money_payments.workspace_id
		AND e.idempotency_key = 'payment_out:' || money_payments.idempotency_key), '')`

func scanOutsidePayment(row pgx.Row) (OutsidePayment, error) {
	var p OutsidePayment
	err := row.Scan(&p.ID, &p.WorkspaceID, &p.AccountID, &p.holdAccountID, &p.AgentID, &p.PayeeID, &p.PayeeName, &p.AmountMinor,
		&p.Currency, &p.Funding, &p.Reference, &p.IdempotencyKey, &p.ValueULXC, &p.Status, &p.Partner, &p.PartnerRef, &p.Detail,
		&p.CreatedAt, &p.UpdatedAt, &p.QuoteID, &p.quoteRef, &p.PartnerCostMinor, &p.FeeMinor, &p.ArrivesMinor, &p.ArrivesCurrency, &p.Rate, &p.ScamCheck, &p.EntryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrOutsidePaymentNotFound
	}
	return p, err
}

// payingAccount is the account a payment is paid from, its company's account in the same currency — which holds the
// money at the partner — and that account's partner account.
type payingAccount struct {
	id, agentID, companyID, partnerRef, partnerID string
}

// PayOutside pays in.AmountMinor of in.Currency to workspaceID's saved payee in.PayeeID, under in.IdempotencyKey: from
// the account in.AccountID, or with in.AgentID set from that agent's account in the currency, or else from the
// company's. With in.QuoteID it is an international payment at that quote (B30.22). The same key again answers the
// payment it first made; with a different payment, ErrIdempotencyKeyReused.
func (s *DualTokenStore) PayOutside(ctx context.Context, workspaceID string, in OutsidePayment) (OutsidePayment, error) {
	if err := in.normalise(true); err != nil {
		return OutsidePayment{}, err
	}
	prior, err := scanOutsidePayment(s.pool.QueryRow(ctx, `SELECT `+outsidePaymentCols+` FROM money_payments
		WHERE workspace_id = $1 AND idempotency_key = $2`, workspaceID, in.IdempotencyKey))
	switch {
	case err == nil && prior.same(in):
		return prior, nil
	case err == nil:
		return OutsidePayment{}, ErrIdempotencyKeyReused
	case !errors.Is(err, ErrOutsidePaymentNotFound):
		return OutsidePayment{}, fmt.Errorf("economy: payment: %w", err)
	}
	if err := s.checkPaymentSigned(ctx, workspaceID, in); err != nil { // B54.33: before anything is screened or held
		return OutsidePayment{}, err
	}

	from, err := s.payingAccount(ctx, workspaceID, in)
	if err != nil {
		return OutsidePayment{}, err
	}
	payee, err := s.PayableOutsidePayee(ctx, workspaceID, in.PayeeID)
	if err != nil {
		return OutsidePayment{}, err
	}
	if err := checkMoneySide(ctx, s.pool, workspaceID, "payee", payeeMoneyKind(payee)); err != nil { // B59.42
		return OutsidePayment{}, err
	}
	if err := checkMoneySide(ctx, s.pool, workspaceID, "currency", moneyKindOf(in.Currency)); err != nil {
		return OutsidePayment{}, err
	}
	if err := coolingOff(payee, in.Currency, in.AmountMinor); err != nil { // B41.111
		return OutsidePayment{}, err
	}
	switch {
	case s.accountPartners == nil:
		return OutsidePayment{}, fmt.Errorf("%w: no account partner is set", ErrAccountNotOpened)
	case s.screener == nil:
		return OutsidePayment{}, fmt.Errorf("%w: no screener is set, so no money moves out", partners.ErrScreeningUnavailable)
	}
	p := in
	p.ID, p.WorkspaceID, p.AccountID, p.AgentID, p.PayeeName, p.Status =
		"mpay_"+uuid.NewString(), workspaceID, from.id, from.agentID, payee.Name, PaymentPending
	if p.Partner, err = s.outsidePartner(ctx, p, payee); err != nil {
		return OutsidePayment{}, fmt.Errorf("economy: payment: %w", err)
	}
	if usdc := p.Currency == CurrencyUSDC; usdc != (payee.Address != "") || usdc && (p.QuoteID != "" || !p.viaStablecoin() && !s.viaMoneyLayer(p)) {
		// B46.18: USDC goes only to a saved USDC address, from an agent's wallet on the money layer or (B30.33) from the
		// company's USDC account at the stablecoin partner
		return OutsidePayment{}, fmt.Errorf("%w: a USDC address is paid in USDC from an agent's wallet or the company's USDC account, and USDC only to a saved USDC address", ErrOutsidePayment)
	}
	if p.viaStablecoin() && p.Funding == FundingLive { // B30.33: stablecoins is RED, so live USDC waits for its clearance
		c, _ := CapabilityByKey(CapabilityStablecoins)
		refusal, err := capabilityLive(ctx, s.pool, workspaceID, c)
		if err != nil {
			return OutsidePayment{}, err
		}
		if refusal != nil {
			return OutsidePayment{}, refusal
		}
	}
	var payer string
	if p.QuoteID == "" && payeeCurrency(payee) != p.Currency { // B30.22: never sent without its fee and rate shown first
		return OutsidePayment{}, fmt.Errorf("%w: %s's account is in %s: an international payment is made at a quote. POST /v1/money/payments/quote first, then pay with its quote_id",
			ErrOutsidePayment, payee.Name, payeeCurrency(payee))
	}
	if p.QuoteID != "" {
		q, err := s.usableQuote(ctx, workspaceID, in, from, payee)
		if err != nil {
			return OutsidePayment{}, err
		}
		p.quoteRef, p.PartnerCostMinor, p.FeeMinor, p.ArrivesMinor, p.ArrivesCurrency, p.Rate = q.PartnerRef, q.PartnerCostMinor, q.FeeMinor, q.ArrivesMinor, q.ArrivesCurrency, q.Rate
		if payer, err = s.payerName(ctx, workspaceID); err != nil {
			return OutsidePayment{}, err
		}
	}
	if p.AgentID != "" {
		if p.ValueULXC, err = s.paymentValue(ctx, p); err != nil {
			return OutsidePayment{}, err
		}
		ctx = WithAgentRequest(ctx, AgentRequest{Payment: true, At: in.at, Fingerprint: paymentOutFingerprint(p, p.PayeeID),
			Payee:    Payee{Kind: "outside", ID: payee.ID, Name: payee.Name},
			Memo:     paymentOutMemo(p, payee.Name),
			PaidFrom: PaidFrom{Kind: "account", AccountID: from.id, Currency: p.Currency, AmountMinor: p.AmountMinor, funding: p.Funding}})
	}

	// B50.1: screened before the locks: screening takes a connection of its own, and one held under the locks while
	// other payments wait on them with theirs could leave it none.
	if err := s.screener.ScreenPayment(ctx, screening.Payment{WorkspaceID: workspaceID, ID: p.screenKey(), Capability: CapabilityPaymentsOut,
		Direction: "out", Counterparty: payee.Name, AmountMinor: p.AmountMinor, Currency: p.Currency, Funding: p.Funding}); err != nil {
		return OutsidePayment{}, err
	}
	var selfHosted bool
	if payee.Address != "" { // B48.7: and the address it goes to
		if selfHosted, err = s.screenAddress(ctx, p, payee); err != nil {
			return OutsidePayment{}, err
		}
	}
	if payer != "" { // B30.22: an international payment screens its payer too
		if err := s.screener.ScreenPayment(ctx, screening.Payment{WorkspaceID: workspaceID, ID: p.key("payer"), Capability: CapabilityPaymentsOut,
			Direction: "out", Counterparty: payer, AmountMinor: p.AmountMinor, Currency: p.Currency, Funding: p.Funding}); err != nil {
			return OutsidePayment{}, err
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return OutsidePayment{}, fmt.Errorf("economy: payment: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if in.signed { // B54.33: the challenge is spent only with the payment it pays
		if err := s.authorizePaymentTx(ctx, tx, workspaceID, in); err != nil {
			return OutsidePayment{}, err
		}
	}
	if p.AgentID != "" {
		if err := lockAgent(ctx, tx, workspaceID, p.AgentID); err != nil {
			return OutsidePayment{}, err
		}
	}
	// The company's account and the paying one, in id order: every payment out in this currency waits its turn for the
	// hold, and a payment in waits for the balance read here.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM money_accounts WHERE id = ANY($1) ORDER BY id FOR UPDATE`, []string{from.companyID, from.id}); err != nil {
		return OutsidePayment{}, fmt.Errorf("economy: payment: %w", err)
	}
	if err := s.coolingOffTx(ctx, tx, payee, p.Currency, p.AmountMinor); err != nil { // B50.21
		return OutsidePayment{}, err
	}
	if selfHosted {
		if err := addressProofTx(ctx, tx, p, payee); err != nil {
			return OutsidePayment{}, err
		}
	}
	var held int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(balance_minor), 0)::bigint FROM money_account_balances WHERE account_id = $1 AND funding = $2`,
		from.id, p.Funding).Scan(&held); err != nil {
		return OutsidePayment{}, fmt.Errorf("economy: payment: %w", err)
	}
	if held < p.debit() {
		return OutsidePayment{}, fmt.Errorf("%w: the account holds %s of %s money, and this payment is %s with its fee", ErrAgentFunds,
			minorString(held, p.Currency), p.Funding, minorString(p.debit(), p.Currency))
	}
	if p.AgentID != "" {
		if err := s.enforceAgentRules(ctx, tx, workspaceID, p.AgentID, p.ValueULXC, p.ID); err != nil {
			return OutsidePayment{}, s.refusedMovement(ctx, tx, err)
		}
	}
	// B61.58: the plan's free payments, under their lock, taken after the rules, which may read beyond the transaction.
	if err := s.takePaymentAllowance(ctx, tx, &p); err != nil {
		return OutsidePayment{}, err
	}
	if held < p.debit() { // a local payment's fee, now it is known
		return OutsidePayment{}, fmt.Errorf("%w: the account holds %s of %s money, and this payment is %s with its fee", ErrAgentFunds,
			minorString(held, p.Currency), p.Funding, minorString(p.debit(), p.Currency))
	}
	if p.holdAccountID, err = holdAccount(ctx, tx, workspaceID, p.Currency); err != nil {
		return OutsidePayment{}, err
	}
	var scamCheck any // B41.201: as JSON text, which the simple protocol can send too
	if p.ScamCheck != nil {
		b, err := json.Marshal(p.ScamCheck)
		if err != nil {
			return OutsidePayment{}, fmt.Errorf("economy: payment: %w", err)
		}
		scamCheck = string(b)
	}
	if p, err = scanOutsidePayment(tx.QueryRow(ctx, `INSERT INTO money_payments (id, workspace_id, idempotency_key, account_id, hold_account_id,
		agent_id, payee_id, payee_name, amount_minor, currency, funding, reference, value_ulxc, status, partner,
		quote_id, quote_ref, partner_cost_minor, fee_minor, arrives_minor, arrives_currency, rate, address, scam_check)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24::jsonb) RETURNING `+outsidePaymentCols,
		p.ID, workspaceID, p.IdempotencyKey, p.AccountID, p.holdAccountID, p.AgentID, p.PayeeID, p.PayeeName, p.AmountMinor, p.Currency,
		p.Funding, p.Reference, p.ValueULXC, p.Status, p.Partner, p.QuoteID, p.quoteRef, p.PartnerCostMinor, p.FeeMinor, p.ArrivesMinor,
		p.ArrivesCurrency, p.Rate, payee.Address, scamCheck)); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" { // the same key, paid at the same moment: answer as that one did
			_ = tx.Rollback(ctx)
			return s.PayOutside(ctx, workspaceID, in)
		}
		return OutsidePayment{}, fmt.Errorf("economy: payment: %w", err)
	}
	if _, err := postMoneyTx(ctx, tx, MoneyEntry{WorkspaceID: workspaceID, Capability: CapabilityPaymentsOut, Kind: "payment_out_hold",
		IdempotencyKey: p.key("hold"), Funding: p.Funding, Memo: p.Reference, Postings: []MoneyPosting{
			{AccountID: p.AccountID, AmountMinor: -p.debit()}, {AccountID: p.holdAccountID, AmountMinor: p.debit()}}}, noPartnerPostings); err != nil {
		return OutsidePayment{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return OutsidePayment{}, fmt.Errorf("economy: payment: %w", err)
	}

	res, ok := s.sendOutside(ctx, p, from, payee)
	if !ok { // the partner did not answer: the money stays held, and the payment is sent again when it is read
		return p, nil
	}
	return s.applyPartnerResult(ctx, p, from.partnerID, res)
}

// sendRequest is p as the partner is asked to send it, from from's account at the partner, to payee.
func (p OutsidePayment) sendRequest(from payingAccount, payee OutsidePayee) partners.PaymentRequest {
	return partners.PaymentRequest{ID: p.ID, AccountRef: from.partnerRef, Amount: partners.Money{Minor: p.AmountMinor, Currency: p.Currency},
		Reference: p.Reference, QuoteRef: p.quoteRef, Payee: partners.Payee{Name: payee.Name, SortCode: payee.SortCode,
			AccountNumber: payee.AccountNumber, IBAN: payee.IBAN, BIC: payee.BIC, RoutingNumber: payee.RoutingNumber}}
}

// payingAccount finds the account in pays from, which must be open in in.Currency: in.AccountID, which is in.AgentID's
// when that is set; else in.AgentID's account; else the company's.
func (s *DualTokenStore) payingAccount(ctx context.Context, workspaceID string, in OutsidePayment) (payingAccount, error) {
	return payingAccountOn(ctx, s.pool, workspaceID, in)
}

// payingAccountOn is payingAccount read on q: a move that holds a transaction reads it there, never on a second
// connection (B50.56).
func payingAccountOn(ctx context.Context, q pgxDB, workspaceID string, in OutsidePayment) (payingAccount, error) {
	var a payingAccount
	var purpose, currency, status, companyStatus string
	err := q.QueryRow(ctx, `SELECT a.id, COALESCE(a.agent_id, ''), a.purpose, a.currency, a.status, c.status, c.id, c.partner_account_ref,
			COALESCE((SELECT p.id FROM money_accounts p WHERE p.workspace_id = c.workspace_id AND p.purpose = 'partner'
				AND p.partner_account_ref = c.partner_account_ref AND c.partner_account_ref <> '' LIMIT 1), '')
		FROM money_accounts a JOIN money_accounts c ON c.id = COALESCE(a.parent_account_id, a.id)
		WHERE a.workspace_id = $1 AND a.purpose IN ('company', 'agent') AND a.currency = $2
		  AND (($3 <> '' AND a.id = $3) OR ($3 = '' AND $4 <> '' AND a.agent_id = $4 AND a.status <> 'closed')
		    OR ($3 = '' AND $4 = '' AND a.purpose = 'company' AND a.status <> 'closed'))
		ORDER BY a.created_at DESC LIMIT 1`, workspaceID, in.Currency, in.AccountID, in.AgentID).
		Scan(&a.id, &a.agentID, &purpose, &currency, &status, &companyStatus, &a.companyID, &a.partnerRef, &a.partnerID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return a, fmt.Errorf("%w: no %s account to pay from. Open one at /v1/money/accounts", ErrMoneyAccountNotFound, in.Currency)
	case err != nil:
		return a, fmt.Errorf("economy: payment: %w", err)
	case in.AgentID != "" && a.agentID != in.AgentID:
		return a, fmt.Errorf("%w: an agent pays only from its own account", ErrMoneyAccountNotFound)
	case status != MoneyOpen:
		return a, fmt.Errorf("%w: %s is %s", ErrMoneyAccountNotOpen, a.id, status)
	case companyStatus != MoneyOpen: // B30.24: a frozen company account holds its agents' sub-accounts too
		return a, fmt.Errorf("%w: the company's %s account %s is %s", ErrMoneyAccountNotOpen, currency, a.companyID, companyStatus)
	case a.partnerRef == "" || a.partnerID == "":
		return a, fmt.Errorf("%w: the company's %s account is not held at a partner", ErrMoneyAccountNotOpen, currency)
	}
	return a, nil
}

// paymentValue is what p is worth in µLXC, as the agent's rules count it: dollars at the peg, USDC as dollars, pounds
// and euros at the conversion partner's rate for dollars.
func (s *DualTokenStore) paymentValue(ctx context.Context, p OutsidePayment) (int64, error) {
	if p.Currency == CurrencyUSDC { // millionths of a USDC are µUSD
		if p.debit() > math.MaxInt64/ULXCPerUSDMicro {
			return 0, fmt.Errorf("%w: %s is more than one payment can be", ErrOutsidePayment, minorString(p.AmountMinor, p.Currency))
		}
		return p.debit() * ULXCPerUSDMicro, nil
	}
	cents := p.debit()
	if p.Currency != CurrencyUSD {
		conv, err := s.accountPartners.FX(ctx, CapabilityPaymentsOut)
		if err != nil {
			return 0, fmt.Errorf("economy: value the payment: %w", err)
		}
		q, err := conv.Quote(partners.WithWorkspace(ctx, p.WorkspaceID), partners.FXQuoteRequest{
			ID: "value:" + p.screenKey() + ":" + strconv.FormatInt(cents, 10) + p.Currency, Sell: partners.Money{Minor: cents, Currency: p.Currency},
			Buy: CurrencyUSD})
		if err != nil {
			return 0, fmt.Errorf("economy: value the payment: %w", err)
		}
		cents = q.Buy.Minor
	}
	if cents > math.MaxInt64/(10_000*ULXCPerUSDMicro) {
		return 0, fmt.Errorf("%w: %s is more than one payment can be", ErrOutsidePayment, minorString(p.AmountMinor, p.Currency))
	}
	return cents * 10_000 * ULXCPerUSDMicro, nil
}

// holdAccount is workspaceID's account holding payments out in currency until the partner has them, opened the first
// time. The caller's transaction holds the company's account in currency, so two payments open one.
func holdAccount(ctx context.Context, tx pgx.Tx, workspaceID, currency string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT id FROM money_accounts WHERE workspace_id = $1 AND currency = $2 AND purpose = 'hold'
		AND agent_id IS NULL AND status = 'open' ORDER BY created_at LIMIT 1`, workspaceID, currency).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		id = "macc_" + uuid.NewString()
		_, err = tx.Exec(ctx, `INSERT INTO money_accounts (id, workspace_id, currency, purpose, name) VALUES ($1, $2, $3, 'hold', 'Payments out')`,
			id, workspaceID, currency)
	}
	if err != nil {
		return "", fmt.Errorf("economy: payments-out hold: %w", err)
	}
	return id, nil
}

// applyPartnerResult moves p to where the partner says it stands, with the money entries that take it there: sent
// moves nothing; completed moves the held money out (movements); failed gives it back; returned moves it out and back.
// A state already reached moves nothing again.
func (s *DualTokenStore) applyPartnerResult(ctx context.Context, p OutsidePayment, partnerAccountID string, res partners.Result) (OutsidePayment, error) {
	// B50.56: what res moves through the partner is screened before the transaction, on a connection of its own.
	screened, err := s.screenPartnerResult(ctx, p.ID, res)
	if err != nil {
		return p, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return p, fmt.Errorf("economy: payment: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if p, err = scanOutsidePayment(tx.QueryRow(ctx, `SELECT `+outsidePaymentCols+` FROM money_payments WHERE id = $1 FOR UPDATE`, p.ID)); err != nil {
		return p, err
	}
	if res.Ref != "" {
		p.PartnerRef = res.Ref
	}
	out, back, err := s.movements(ctx, tx, p, partnerAccountID)
	if err != nil {
		return p, err
	}
	var moved []MoneyEntry // what moved money through the partner, monitored once committed
	post := func(kind, key string, outside bool, postings []MoneyPosting) error {
		e := MoneyEntry{WorkspaceID: p.WorkspaceID, Capability: CapabilityPaymentsOut, Kind: kind, IdempotencyKey: key, Funding: p.Funding,
			Memo: p.Reference, Postings: postings}
		if outside {
			e.Counterparty, e.PartnerRef = p.PayeeName, p.PartnerRef
		}
		e, err := postMoneyTx(ctx, tx, e, screened)
		if outside && err == nil {
			moved = append(moved, e)
		}
		return err
	}
	status, was := p.Status, p.Status
	switch res.Status {
	case partners.StatusPending:
		if status == PaymentPending {
			status = PaymentSent
		}
	case partners.StatusFailed:
		if status == PaymentPending || status == PaymentSent {
			if err := post("payment_out_failed", p.key("failed"), false, []MoneyPosting{{AccountID: p.holdAccountID, AmountMinor: -p.debit()},
				{AccountID: p.AccountID, AmountMinor: p.debit()}}); err != nil {
				return p, err
			}
			if err := releaseAllowance(ctx, tx, p.allowance(), p.ID); err != nil { // B61.58: it gives its free use back
				return p, err
			}
			status = PaymentFailed
		}
	case partners.StatusCompleted, partners.StatusReturned:
		if status == PaymentPending || status == PaymentSent {
			if err := post("payment_out", p.screenKey(), true, out); err != nil {
				return p, err
			}
			status = PaymentCompleted
		}
		if res.Status == partners.StatusReturned && status == PaymentCompleted {
			if err := post("payment_out_returned", p.key("returned"), true, back); err != nil {
				return p, err
			}
			if err := releaseAllowance(ctx, tx, p.allowance(), p.ID); err != nil { // B61.58
				return p, err
			}
			status = PaymentReturned
		}
	default:
		return p, fmt.Errorf("economy: the partner answered %q for payment %s", res.Status, p.ID)
	}
	if res.Detail != "" {
		p.Detail = res.Detail
	}
	if p, err = scanOutsidePayment(tx.QueryRow(ctx, `UPDATE money_payments SET status = $2, partner_ref = $3, detail = $4, updated_at = now()
		WHERE id = $1 RETURNING `+outsidePaymentCols, p.ID, status, p.PartnerRef, p.Detail)); err != nil {
		return p, fmt.Errorf("economy: payment: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return p, fmt.Errorf("economy: payment: %w", err)
	}
	for _, e := range moved {
		s.monitorMoved(ctx, e)
	}
	if status == PaymentFailed && was != PaymentFailed {
		s.notifyPaymentFailed(p)
	}
	if status == PaymentCompleted && was != PaymentCompleted { // B63.1: measured once it has settled, never in its transaction
		s.measurePaymentOut(ctx, p)
	}
	return p, nil
}

// screenPartnerResult screens what applyPartnerResult would move through the partner for payment id, read without a
// lock, when res completes or returns it (B50.56). A payment that moves on before its transaction reads it is refused
// as not screened.
func (s *DualTokenStore) screenPartnerResult(ctx context.Context, id string, res partners.Result) (PaymentScreener, error) {
	if res.Status != partners.StatusCompleted && res.Status != partners.StatusReturned {
		return noPartnerPostings, nil
	}
	p, err := scanOutsidePayment(s.pool.QueryRow(ctx, `SELECT `+outsidePaymentCols+` FROM money_payments WHERE id = $1`, id))
	if err != nil {
		return nil, err
	}
	entry := func(key string, back bool) firstScreening {
		return firstScreening{MoneyEntry{WorkspaceID: p.WorkspaceID, Capability: CapabilityPaymentsOut, IdempotencyKey: key, Funding: p.Funding,
			Counterparty: p.PayeeName}, p.partnerPostings(back)}
	}
	var entries []firstScreening
	open := p.Status == PaymentPending || p.Status == PaymentSent
	if open {
		entries = append(entries, entry(p.screenKey(), false))
	}
	if res.Status == partners.StatusReturned && (open || p.Status == PaymentCompleted) {
		entries = append(entries, entry(p.key("returned"), true))
	}
	return s.screenBefore(ctx, entries...), nil
}

// RefreshOutsidePayment reads workspaceID's payment id — with agentID set, only that agent's — and first asks the
// partner where it stands unless it has failed or come back: a payment the partner never answered is sent again.
func (s *DualTokenStore) RefreshOutsidePayment(ctx context.Context, workspaceID, agentID, id string) (OutsidePayment, error) {
	p, err := scanOutsidePayment(s.pool.QueryRow(ctx, `SELECT `+outsidePaymentCols+` FROM money_payments
		WHERE id = $1 AND workspace_id = $2 AND ($3 = '' OR agent_id = $3)`, id, workspaceID, agentID))
	if err != nil || p.Status == PaymentFailed || p.Status == PaymentReturned || s.accountPartners == nil {
		return p, err
	}
	partner, err := s.accountPartners.Account(ctx, CapabilityPaymentsOut)
	if err != nil {
		return p, fmt.Errorf("economy: payment: %w", err)
	}
	from, err := s.payingAccount(ctx, workspaceID, OutsidePayment{AccountID: p.AccountID, AgentID: p.AgentID, Currency: p.Currency})
	if err != nil {
		return p, err
	}
	var res partners.Result
	if p.PartnerRef == "" {
		payee, err := s.outsidePayee(ctx, s.pool, workspaceID, p.PayeeID, "")
		if err != nil {
			return p, err
		}
		if payee.DetailsChangedAt != nil && payee.DetailsChangedAt.After(p.CreatedAt) { // B41.112: never resent to details changed since
			var started bool
			if err := s.pool.QueryRow(ctx, `SELECT send_started_at IS NOT NULL FROM money_payments WHERE id = $1`, p.ID).Scan(&started); err != nil {
				return p, fmt.Errorf("economy: payment: %w", err)
			}
			if started { // B54.17: it may have gone to the details it was sent to, so it stays held for that send's answer
				return scanOutsidePayment(s.pool.QueryRow(ctx, `UPDATE money_payments SET detail = $2, updated_at = now() WHERE id = $1
					RETURNING `+outsidePaymentCols, p.ID, "the payee's details changed after this payment was sent: it waits for the answer to that send"))
			}
			return s.applyPartnerResult(ctx, p, from.partnerID, partners.Result{Status: partners.StatusFailed,
				Detail: "the payee's bank details changed after this payment was made, so it was not sent"})
		}
		ok := false
		if res, ok = s.sendOutside(ctx, p, from, payee); !ok {
			return p, nil
		}
	} else if p.viaStablecoin() {
		res, err = s.stablecoinStatus(ctx, p)
	} else if p.Partner != partner.Name() && p.Partner != money.SandboxName {
		return p, nil // B46.8: a live adapter tells where its transfer stands by its webhook (SettleOutsidePayment)
	} else { // the sandbox's transfers are the Test account partner's
		res, err = partner.PaymentStatus(partners.WithWorkspace(ctx, workspaceID), p.PartnerRef)
	}
	if err != nil { // shortcut: a partner that forgot the payment (the Test partner after a restart) leaves it as it was; upgrade with a real partner's webhooks
		return p, nil
	}
	return s.applyPartnerResult(ctx, p, from.partnerID, res)
}

// OutsidePayments is workspaceID's payments out — with agentID set, only that agent's — newest first, at most 200.
func (s *DualTokenStore) OutsidePayments(ctx context.Context, workspaceID, agentID string) ([]OutsidePayment, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+outsidePaymentCols+` FROM money_payments WHERE workspace_id = $1 AND ($2 = '' OR agent_id = $2)
		ORDER BY created_at DESC, id LIMIT 200`, workspaceID, agentID)
	if err != nil {
		return nil, fmt.Errorf("economy: payments: %w", err)
	}
	defer rows.Close()
	out := []OutsidePayment{}
	for rows.Next() {
		p, err := scanOutsidePayment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
