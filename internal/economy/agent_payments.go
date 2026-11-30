package economy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/workspace"
)

// agent_payments.go — B19.3: ONE COMPANY'S AGENTS PAY EACH OTHER, INSIDE THE CLOSED LOOP.
//
// A payment is ONE entry of two postings: agent:<payer> −amount, agent:<payee> +amount. The LXC never
// leaves the workspace — lxc_balances and lxc_ledger do not move, and neither do the 'workspace' and
// 'spend' accounts — so it cannot mint, redeem or reach another company. The payer's rules (B19.2) judge
// it as spending: its active hours, its limits per payment, day and month, and its approval amount.

// ErrSameAgent: an agent cannot pay itself.
var ErrSameAgent = errors.New("economy: an agent cannot pay itself")

// ErrWashTrade: a payment to another company's agent that the single-party detector refused.
var ErrWashTrade = errors.New("economy: refused as a wash trade")

// AgentPayment is one payment between two of a workspace's agents — or, through the marketplace, to
// another company's agent (B19.15): then EntryID is the use on the company's marketplace bill, ToWorkspaceID
// the company paid, and neither agent's balance moves (the company's bill carries it).
type AgentPayment struct {
	EntryID         string `json:"entry_id"`
	FromAgentID     string `json:"from_agent_id"`
	ToAgentID       string `json:"to_agent_id"`
	AmountULXC      int64  `json:"amount_ulxc"`
	FromBalanceULXC int64  `json:"from_balance_ulxc"`
	ToBalanceULXC   int64  `json:"to_balance_ulxc"`
	Memo            string `json:"memo,omitempty"`
	ToWorkspaceID   string `json:"to_workspace_id,omitempty"`
	Via             string `json:"via,omitempty"` // "marketplace": on the company's monthly marketplace bill
}

// CompanyPayments is what a payment to another company's agent needs of the marketplace (B19.15).
// *market.Store satisfies it.
type CompanyPayments interface {
	// CompanyPayeeRefusal says why payerWorkspaceID may not pay payeeWorkspaceID's agents, or "".
	CompanyPayeeRefusal(ctx context.Context, payerWorkspaceID, payeeWorkspaceID string) (string, error)
	// ChargeAgentPayment records the payment, in tx, on the paying company's marketplace bill, as the use useID
	// when it is given (B50.15: a payment with an Idempotency-Key) and a new one when it is "".
	ChargeAgentPayment(ctx context.Context, tx pgx.Tx, useID, payerWorkspaceID, fromAgentID, payeeWorkspaceID, toAgentID string,
		amount int64, memo string, at time.Time) (string, error)
}

// SetCompanyPayments lets agents pay other companies' agents through the marketplace. Unset, an agent of
// another company is one this workspace does not have.
func (s *DualTokenStore) SetCompanyPayments(c CompanyPayments) { s.companyPayments = c }

// AgentOfKey returns the agent a key is attached to, and its workspace; ErrAgentNotFound for a key
// attached to none.
func (s *DualTokenStore) AgentOfKey(ctx context.Context, scopedKeyID string) (agentID, workspaceID string, err error) {
	err = s.pool.QueryRow(ctx, `SELECT a.id, a.workspace_id FROM agent_account_keys k JOIN agent_accounts a ON a.id = k.agent_id
		WHERE k.scoped_key_id = $1`, scopedKeyID).Scan(&agentID, &workspaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrAgentNotFound
	}
	return agentID, workspaceID, err
}

// PayAgent moves amount µLXC from one of workspaceID's agents to another.
func (s *DualTokenStore) PayAgent(ctx context.Context, workspaceID, fromAgentID, toAgentID string, amount int64, memo string) (AgentPayment, error) {
	pay := AgentPayment{FromAgentID: fromAgentID, ToAgentID: toAgentID, AmountULXC: amount, Memo: memo}
	if amount <= 0 {
		return pay, errors.New("economy: the amount must be positive")
	}
	if fromAgentID == toAgentID {
		return pay, ErrSameAgent
	}
	if err := checkPaymentMemo(memo); err != nil {
		return pay, err
	}
	ctx = WithAgentRequest(ctx, AgentRequest{Payment: true, Fingerprint: paymentFingerprint(fromAgentID, toAgentID, amount, memo),
		Payee: Payee{Kind: "agent", ID: toAgentID}, Memo: memo})
	if s.companyPayments != nil {
		var payeeWorkspace string
		err := s.pool.QueryRow(ctx, `SELECT workspace_id FROM agent_accounts WHERE id = $1`, toAgentID).Scan(&payeeWorkspace)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return pay, fmt.Errorf("economy: payee agent: %w", err)
		}
		if err == nil && payeeWorkspace != workspaceID {
			return s.payCompanyAgent(ctx, workspaceID, payeeWorkspace, pay)
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return pay, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	entry := uuid.New()
	if key, _ := ctx.Value(moveKeyKey{}).(string); key != "" {
		// B50.1: with an Idempotency-Key the entry is the key's, so a retry finds what it first posted.
		entry = uuid.NewSHA1(uuid.NameSpaceOID, []byte("agent_pay\x00"+workspaceID+"\x00"+fromAgentID+"\x00"+key))
	}
	if pay, err = s.payAgentTx(ctx, tx, workspaceID, pay, entry); err != nil {
		return pay, s.refusedMovement(ctx, tx, err)
	}
	return pay, tx.Commit(ctx)
}

// payCompanyAgent pays another company's agent through the marketplace (B19.15): the single-party detector
// first, then the paying agent's rules exactly as for a payment inside the company, then one billed use on
// the company's monthly marketplace bill — in the rules' transaction, so the next payment's limits count it.
func (s *DualTokenStore) payCompanyAgent(ctx context.Context, workspaceID, payeeWorkspace string, pay AgentPayment) (AgentPayment, error) {
	pay.ToWorkspaceID, pay.Via = payeeWorkspace, "marketplace"
	if err := workspace.CheckMoneyWall(ctx, s.pool, workspaceID, payeeWorkspace); err != nil {
		return pay, err
	}
	refusal, err := s.companyPayments.CompanyPayeeRefusal(ctx, workspaceID, payeeWorkspace)
	if err != nil {
		return pay, err
	}
	if refusal != "" {
		return pay, fmt.Errorf("%w: %s", ErrWashTrade, refusal)
	}
	// B22.1: paying another owner is AMBER — the company's marketplace bill is real money once Stripe is live.
	if err := s.requireBilledCapability(ctx, s.pool, workspaceID, CapabilityPayAnotherOwner); err != nil {
		return pay, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return pay, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockAgent(ctx, tx, workspaceID, pay.FromAgentID); err != nil {
		return pay, err
	}
	// B50.15: with an Idempotency-Key the use is the key's; under the payer's lock, one already recorded is a retry: the
	// same payment answers as made and moves nothing, another under the same key is refused. Checked before the rules,
	// so the first payment's own spend does not refuse its retry.
	useID := ""
	if key, _ := ctx.Value(moveKeyKey{}).(string); key != "" {
		useID = "use_" + uuid.NewSHA1(uuid.NameSpaceOID, []byte("agent_pay_company\x00"+workspaceID+"\x00"+pay.FromAgentID+"\x00"+key)).String()
		var paidTo, paidMemo string
		var paid int64
		err := tx.QueryRow(ctx, `SELECT payee_agent_id, price_ulxc, memo FROM market_uses WHERE id = $1`, useID).Scan(&paidTo, &paid, &paidMemo)
		switch {
		case err == nil && (paidTo != pay.ToAgentID || paid != pay.AmountULXC || paidMemo != pay.Memo):
			return pay, ErrIdempotencyKeyReused
		case err == nil:
			pay.EntryID = useID
			pay.FromBalanceULXC, err = accountBalance(ctx, tx, workspaceID, agentAccount(pay.FromAgentID))
			return pay, err
		case !errors.Is(err, pgx.ErrNoRows):
			return pay, fmt.Errorf("economy: earlier payment: %w", err)
		}
	}
	// B30.8: neither a frozen payer nor a frozen payee moves money with another owner.
	c, _ := CapabilityByKey(CapabilityPayAnotherOwner)
	if err := refuseFrozen(ctx, tx, workspaceID, c); err != nil {
		return pay, err
	}
	if err := refusePayeeFrozen(ctx, tx, payeeWorkspace, c); err != nil {
		return pay, err
	}
	if err := refuseUnconfirmed(ctx, tx, workspaceID, c); err != nil { // B61.52: nor an unconfirmed payer
		return pay, err
	}
	if err := s.enforceAgentRules(ctx, tx, workspaceID, pay.FromAgentID, pay.AmountULXC, "company:"+payeeWorkspace); err != nil {
		return pay, s.refusedMovement(ctx, tx, err)
	}
	if pay.EntryID, err = s.companyPayments.ChargeAgentPayment(ctx, tx, useID, workspaceID, pay.FromAgentID, payeeWorkspace, pay.ToAgentID,
		pay.AmountULXC, pay.Memo, agentRequestFrom(ctx).At); err != nil {
		return pay, err
	}
	if pay.FromBalanceULXC, err = accountBalance(ctx, tx, workspaceID, agentAccount(pay.FromAgentID)); err != nil {
		return pay, err
	}
	return pay, tx.Commit(ctx)
}

// paymentFingerprint is what an approval of a payment is for: the payer, the payee, the amount and the memo.
func paymentFingerprint(fromAgentID, toAgentID string, amount int64, memo string) string {
	fp := sha256.Sum256([]byte("payment\x00" + fromAgentID + "\x00" + toAgentID + "\x00" + strconv.FormatInt(amount, 10) + "\x00" + memo))
	return hex.EncodeToString(fp[:])
}

// payAgentTx posts pay as entry inside tx, judged by the payer's rules. Its refusals are returned as
// they are; PayAgent files the approval one needs.
func (s *DualTokenStore) payAgentTx(ctx context.Context, tx pgx.Tx, workspaceID string, pay AgentPayment, entry uuid.UUID) (AgentPayment, error) {
	fromAgentID, toAgentID, amount, memo := pay.FromAgentID, pay.ToAgentID, pay.AmountULXC, pay.Memo
	// B61.52: nothing moves between an unconfirmed account's own agents, asked by a route, the connector or a schedule.
	if c, ok := CapabilityByKey("move_between_own_agents"); ok {
		if err := refuseUnconfirmedAnyClass(ctx, tx, workspaceID, c); err != nil {
			return pay, err
		}
	}
	// Both agents' rows, in id order, so two opposite payments cannot deadlock.
	first, second := fromAgentID, toAgentID
	if second < first {
		first, second = second, first
	}
	for _, id := range []string{first, second} {
		if err := lockAgent(ctx, tx, workspaceID, id); err != nil {
			return pay, err
		}
	}
	// B50.1: under both locks, an entry already posted is a retry: the same payment answers as made and moves nothing,
	// another under the same key is refused.
	var paidTo, paidMemo string
	var paid int64
	err := tx.QueryRow(ctx, `SELECT account, amount_ulxc, ref FROM agent_postings WHERE entry_id = $1 AND amount_ulxc > 0`, entry).
		Scan(&paidTo, &paid, &paidMemo)
	switch {
	case err == nil && (paidTo != agentAccount(toAgentID) || paid != amount || paidMemo != memo):
		return pay, ErrIdempotencyKeyReused
	case err == nil:
		pay.EntryID = entry.String()
		if pay.FromBalanceULXC, err = accountBalance(ctx, tx, workspaceID, agentAccount(fromAgentID)); err != nil {
			return pay, err
		}
		pay.ToBalanceULXC, err = accountBalance(ctx, tx, workspaceID, agentAccount(toAgentID))
		return pay, err
	case !errors.Is(err, pgx.ErrNoRows):
		return pay, fmt.Errorf("economy: earlier payment: %w", err)
	}
	if err := requireOwner(ctx, tx, toAgentID); err != nil { // B19.11: a payment would give it a balance
		return pay, err
	}
	bal, err := accountBalance(ctx, tx, workspaceID, agentAccount(fromAgentID))
	if err != nil {
		return pay, err
	}
	if bal < amount {
		return pay, agentHolds(ctx, tx, ErrAgentFunds, fromAgentID, bal, 0)
	}
	pay.EntryID = entry.String()
	if err := s.enforceAgentRules(ctx, tx, workspaceID, fromAgentID, amount, pay.EntryID); err != nil {
		return pay, err
	}
	for _, l := range []leg{{agentAccount(fromAgentID), -amount}, {agentAccount(toAgentID), amount}} {
		if _, err := tx.Exec(ctx,
			`INSERT INTO agent_postings (entry_id, workspace_id, account, amount_ulxc, kind, ref, task) VALUES ($1, $2, $3, $4, 'pay', $5, $6)`,
			entry, workspaceID, l.account, l.amount, memo, postingTask(ctx, workspaceID, l.account, l.amount)); err != nil {
			return pay, fmt.Errorf("economy: post payment: %w", err)
		}
	}
	if pay.ToBalanceULXC, err = accountBalance(ctx, tx, workspaceID, agentAccount(toAgentID)); err != nil {
		return pay, err
	}
	pay.FromBalanceULXC = bal - amount
	return pay, nil
}

// AgentStatementLine is one posting on an agent's account, with what it moved against and the balance
// it left.
type AgentStatementLine struct {
	EntryID          string    `json:"entry_id"`
	Kind             string    `json:"kind"` // fund | withdraw | spend | hold | settle | release | pay | platform_fee
	AmountULXC       int64     `json:"amount_ulxc"`
	Counterparty     string    `json:"counterparty"`  // workspace | spend | agent:<id>
	Ref              string    `json:"ref,omitempty"` // a payment's memo, or the request it paid for
	BalanceAfterULXC int64     `json:"balance_after_ulxc"`
	At               time.Time `json:"at"`
	// Label names a platform fee line, with its rate: "Platform fee 3%" (B32.11). Empty on every other kind.
	Label string `json:"label,omitempty"`
	// Model and Source are on a call's lines (spend, hold, settle, release, platform_fee) (B28.93): the model it
	// asked, as its caps count it, and where its answer came from, in words (CallSource). Empty when unknown.
	Model  string `json:"model,omitempty"`
	Source string `json:"source,omitempty"`
}

// callKinds are the kinds a call to a model posts on its agent's account.
var callKinds = map[string]bool{"spend": true, "hold": true, "settle": true, "release": true, LXCTypePlatformFee: true}

// CallSource words where a call's answer came from: token_events.serve_source (0100, 0101). Empty when Lens has no
// record of it yet.
func CallSource(serveSource string) string {
	switch serveSource {
	case "upstream":
		return "Model provider"
	case "cache_hit_exact", "cache_hit_semantic":
		return "Cache"
	case "cache_hit_pooled", "cache_hit_pooled_semantic":
		return "Shared pool"
	case "node":
		return "Node"
	}
	return ""
}

// AgentStatement reads an agent's account, newest first, at most limit lines.
func (s *DualTokenStore) AgentStatement(ctx context.Context, workspaceID, agentID string, limit int) ([]AgentStatementLine, error) {
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_accounts WHERE id = $1 AND workspace_id = $2)`,
		agentID, workspaceID).Scan(&exists); err != nil {
		return nil, fmt.Errorf("economy: agent statement: %w", err)
	}
	if !exists {
		return nil, ErrAgentNotFound
	}
	// A call's lines are referenced by its hold (lxc_reservations) or its pre-serve debit (agent_debit_settlements),
	// both of which carry the request's token_events request_id; its token_events row is written within the call.
	rows, err := s.pool.Query(ctx, `
		SELECT l.entry_id::text, l.kind, l.amount_ulxc, l.counterparty, l.ref, l.balance_after, l.created_at, l.fee_bps,
		       COALESCE(l.model, ''),
		       COALESCE(CASE WHEN l.kind = ANY($4) THEN (
		         SELECT t.serve_source FROM token_events t
		          WHERE t.workspace_id = $1
		            AND t.request_id = COALESCE(
		                  (SELECT r.request_id FROM lxc_reservations r WHERE r.reservation_id = l.ref AND r.workspace_id = $1),
		                  (SELECT d.request_id FROM agent_debit_settlements d WHERE d.debit_key = l.ref AND d.workspace_id = $1))
		            AND t.created_at BETWEEN l.created_at - interval '15 minutes' AND l.created_at + interval '15 minutes'
		          ORDER BY t.created_at LIMIT 1) END, '') FROM (
		  SELECT p.id, p.entry_id, p.kind, p.amount_ulxc, p.ref, p.created_at, p.fee_bps, p.model,
		         COALESCE((SELECT o.account FROM agent_postings o WHERE o.entry_id = p.entry_id AND o.id <> p.id LIMIT 1), '') AS counterparty,
		         sum(p.amount_ulxc) OVER (ORDER BY p.id)::bigint AS balance_after
		    FROM agent_postings p WHERE p.workspace_id = $1 AND p.account = $2
		   ORDER BY p.id DESC LIMIT $3) l
		ORDER BY l.id DESC`, workspaceID, agentAccount(agentID), limit, callKindList())
	if err != nil {
		return nil, fmt.Errorf("economy: agent statement: %w", err)
	}
	defer rows.Close()
	out := []AgentStatementLine{}
	for rows.Next() {
		var l AgentStatementLine
		var feeBPS *int64
		var serveSource string
		if err := rows.Scan(&l.EntryID, &l.Kind, &l.AmountULXC, &l.Counterparty, &l.Ref, &l.BalanceAfterULXC, &l.At, &feeBPS,
			&l.Model, &serveSource); err != nil {
			return nil, err
		}
		if callKinds[l.Kind] {
			l.Source = CallSource(serveSource)
		}
		if l.Kind == LXCTypePlatformFee && feeBPS != nil {
			l.Label = FeeLabel(*feeBPS)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func callKindList() []string {
	out := make([]string, 0, len(callKinds))
	for k := range callKinds {
		out = append(out, k)
	}
	return out
}
