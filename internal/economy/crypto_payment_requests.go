package economy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/money/smartaccount"
	"github.com/talyvor/lens/internal/partners"
)

// crypto_payment_requests.go — B48.10: ASKING TO BE PAID INTO AN AGENT'S CRYPTO WALLET.
//
// An agent, or its owner, asks for an amount of USDC on one network the chain indexer reads, with a memo and an expiry.
// The request is a link to share, an EIP-681 URI for a wallet or a QR code, and an x402 payment requirement for an
// agent. Nothing here moves money: when the indexer posts a deposit into the wallet (ChainIndexer.move), the deposit
// is matched to the wallet's oldest open request it fits — one naming the sender, whatever it pays; otherwise one
// naming no payer that it pays exactly, before its expiry — and never a deposit from the workspace's own wallets (an
// owner's top-up pays no request). A reorg that takes the deposit back takes back its match. A request naming its
// payer is then paid, partly paid (what is left is shown), or overpaid (the owner says refund or keep); a payment seen
// after the expiry does not count and is shown as late. A request naming a payer that is another Talyvor agent lands
// in that agent's owner's approvals, with the trust Talyvor has in the requester; the requester is answered the same
// whether the address is a Talyvor agent's or not, and a workspace names at most PayerRequestsPerDay payers a day.

var (
	// ErrCryptoRequest: arguments a request cannot have.
	ErrCryptoRequest = errors.New("economy: invalid request to be paid")
	// ErrCryptoRequestNotFound: no such request in this workspace.
	ErrCryptoRequestNotFound = errors.New("economy: no such request to be paid")
	// ErrCryptoRequestConflict: the Idempotency-Key was used before for another request.
	ErrCryptoRequestConflict = errors.New("economy: this Idempotency-Key was already used for a different request")
	// ErrCryptoRequestLimit: the workspace named PayerRequestsPerDay payers in the last day.
	ErrCryptoRequestLimit = errors.New("economy: this workspace has asked named payers as many times as it may today")
	// ErrCryptoRequestChain: the network's node did not say the token's EIP-712 domain.
	ErrCryptoRequestChain = errors.New("economy: the network's node could not be read; try again")
)

// DefaultPayerRequestsPerDay is how many requests naming a payer a workspace may make a day — a proposal for Nicolai.
const DefaultPayerRequestsPerDay = 20

// CryptoRequestLinkBase is the app's page for a request: the link that is shared.
const CryptoRequestLinkBase = "https://app.talyvor.com/request/"

// CryptoRequestIn is a request as asked for.
type CryptoRequestIn struct {
	WorkspaceID    string    `json:"-"`
	AgentID        string    `json:"-"`
	Token          string    `json:"token"` // USDC, the one token the indexer reads
	Network        string    `json:"network"`
	AmountMinor    int64     `json:"amount_minor"` // micro-USDC
	Memo           string    `json:"memo"`
	ExpiresAt      time.Time `json:"expires_at"`
	PayerAddress   string    `json:"payer_address,omitempty"` // only this address's payments count; a Talyvor agent's is asked in its owner's approvals
	IdempotencyKey string    `json:"-"`
	CreatedBy      string    `json:"-"`
}

// CryptoRequestPayment is one deposit matched to a request.
type CryptoRequestPayment struct {
	TxHash       string    `json:"tx_hash"`
	Counterparty string    `json:"from"`
	AmountMinor  int64     `json:"amount_minor"`
	Late         bool      `json:"late"` // seen after the request expired: it does not count
	SeenAt       time.Time `json:"seen_at"`
}

// CryptoRequest is a request as kept, with where it stands.
type CryptoRequest struct {
	ID             string                 `json:"id"`
	AgentID        string                 `json:"agent_id,omitempty"`
	Token          string                 `json:"token"`
	Network        string                 `json:"network"`
	ChainID        int64                  `json:"chain_id"`
	Asset          string                 `json:"asset"` // the token's contract
	AssetName      string                 `json:"-"`     // its EIP-712 domain, as the contract says
	AssetVersion   string                 `json:"-"`
	PayTo          string                 `json:"pay_to"`
	AmountMinor    int64                  `json:"amount_minor"`
	Memo           string                 `json:"memo"`
	ExpiresAt      time.Time              `json:"expires_at"`
	PayerAddress   string                 `json:"payer_address,omitempty"`
	ApprovalID     string                 `json:"-"`      // in the payer's workspace: never shown to the requester
	Status         string                 `json:"status"` // open | partial | paid | overpaid | expired
	ReceivedMinor  int64                  `json:"received_minor"`
	RemainingMinor int64                  `json:"remaining_minor"`
	OverpaidMinor  int64                  `json:"overpaid_minor"`
	LateMinor      int64                  `json:"late_minor"`
	Overpayment    string                 `json:"overpayment,omitempty"` // the owner's decision: refund | keep
	Payments       []CryptoRequestPayment `json:"payments,omitempty"`
	CreatedAt      time.Time              `json:"created_at"`
	Link           string                 `json:"link"`
	URI            string                 `json:"uri"` // EIP-681: what the QR code encodes
	X402           map[string]any         `json:"x402,omitempty"`
}

// fill works out where r stands at now, and its link, URI and — while something is due — its x402 requirement.
func (r *CryptoRequest) fill(now time.Time) {
	r.RemainingMinor, r.OverpaidMinor = max(0, r.AmountMinor-r.ReceivedMinor), max(0, r.ReceivedMinor-r.AmountMinor)
	switch {
	case r.OverpaidMinor > 0:
		r.Status = "overpaid"
	case r.RemainingMinor == 0:
		r.Status = "paid"
	case !now.Before(r.ExpiresAt):
		r.Status = "expired"
	case r.ReceivedMinor > 0:
		r.Status = "partial"
	default:
		r.Status = "open"
	}
	r.Link = CryptoRequestLinkBase + r.ID
	r.URI = fmt.Sprintf("ethereum:%s@%d/transfer?address=%s&uint256=%d", r.Asset, r.ChainID, r.PayTo, r.RemainingMinor)
	r.X402 = nil
	if r.Status == "open" || r.Status == "partial" {
		r.X402 = map[string]any{"x402Version": 1, "accepts": []map[string]any{{
			"scheme": "exact", "network": r.Network, "maxAmountRequired": strconv.FormatInt(r.RemainingMinor, 10),
			"resource": r.Link, "description": r.Memo, "mimeType": "application/json", "payTo": r.PayTo,
			"maxTimeoutSeconds": int64(r.ExpiresAt.Sub(now).Seconds()), "asset": r.Asset,
			"extra": map[string]any{"name": r.AssetName, "version": r.AssetVersion}}}}
	}
}

// usdcString is minor micro-USDC as a decimal: 25.5 for 25500000.
func usdcString(minor int64) string {
	s := fmt.Sprintf("%d.%06d", minor/1_000000, minor%1_000000)
	return strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
}

// CreatePaymentRequest keeps a request to be paid into in.AgentID's wallet. The same Idempotency-Key with the same
// arguments answers the same request.
func (x *ChainIndexer) CreatePaymentRequest(ctx context.Context, in CryptoRequestIn) (CryptoRequest, error) {
	in.Token, in.Memo, in.PayerAddress = strings.ToUpper(strings.TrimSpace(in.Token)), strings.TrimSpace(in.Memo), strings.TrimSpace(in.PayerAddress)
	n, ok := x.nets[in.Network]
	switch {
	case !ok:
		return CryptoRequest{}, fmt.Errorf("%w: network is one of %s", ErrCryptoRequest, strings.Join(x.Networks(), ", "))
	case in.Token != "" && in.Token != money.USDC:
		return CryptoRequest{}, fmt.Errorf("%w: token is USDC", ErrCryptoRequest)
	case in.AmountMinor <= 0:
		return CryptoRequest{}, fmt.Errorf("%w: amount_minor is micro-USDC above 0", ErrCryptoRequest)
	case len(in.Memo) > 140:
		return CryptoRequest{}, fmt.Errorf("%w: a memo is at most 140 characters", ErrCryptoRequest)
	case !in.ExpiresAt.After(time.Now()):
		return CryptoRequest{}, fmt.Errorf("%w: expires_at is in the future", ErrCryptoRequest)
	case in.IdempotencyKey == "":
		return CryptoRequest{}, fmt.Errorf("%w: an Idempotency-Key is required", ErrCryptoRequest)
	}
	if in.PayerAddress != "" {
		if in.PayerAddress = smartaccount.Checksum(in.PayerAddress); in.PayerAddress == "" {
			return CryptoRequest{}, fmt.Errorf("%w: payer_address is an 0x address", ErrCryptoRequest)
		}
	}
	var payTo string
	var own bool
	// own: the payer named is one of the workspace's own addresses (ownAddressSQL).
	err := x.s.pool.QueryRow(ctx, `SELECT a.address, ($3 <> '' AND `+ownAddressSQL+`)
		FROM agent_smart_accounts a, (SELECT $2::text AS own_ws, $3::text AS own_addr) own WHERE a.agent_id = $1 AND a.workspace_id = $2`,
		in.AgentID, in.WorkspaceID, in.PayerAddress).Scan(&payTo, &own)
	if errors.Is(err, pgx.ErrNoRows) {
		return CryptoRequest{}, ErrSmartAccountNotFound
	}
	if err != nil {
		return CryptoRequest{}, fmt.Errorf("economy: request to be paid: %w", err)
	}
	// A payer that is another Talyvor agent is asked in its owner's approvals.
	var payerWS, payerAgent string
	if in.PayerAddress != "" {
		if own { // its deposits never pay a request
			return CryptoRequest{}, fmt.Errorf("%w: payer_address is one of this workspace's own wallets", ErrCryptoRequest)
		}
		err := x.s.pool.QueryRow(ctx, `SELECT workspace_id, agent_id FROM agent_smart_accounts WHERE lower(address) = lower($1)`,
			in.PayerAddress).Scan(&payerWS, &payerAgent)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return CryptoRequest{}, fmt.Errorf("economy: request to be paid: %w", err)
		}
		if payerAgent != "" {
			if _, err := x.s.expireApprovals(ctx, payerAgent, "crypto_request:"+in.AgentID); err != nil {
				return CryptoRequest{}, err
			}
		}
	}

	assetName, assetVersion, err := n.Chain.TokenDomain(ctx, n.USDC)
	if err != nil {
		slog.Warn("request to be paid: the token's EIP-712 domain", "network", in.Network, "err", err)
		return CryptoRequest{}, ErrCryptoRequestChain
	}
	id := "cpr_" + uuid.NewString()
	tx, err := x.s.pool.Begin(ctx)
	if err != nil {
		return CryptoRequest{}, fmt.Errorf("economy: request to be paid: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if in.PayerAddress != "" {
		// Counted under the workspace's lock, held to the commit, so requests made at once cannot pass the cap together.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('crypto_payment_requests:' || $1))`, in.WorkspaceID); err != nil {
			return CryptoRequest{}, fmt.Errorf("economy: request to be paid: %w", err)
		}
		var replay bool
		var named int
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crypto_payment_requests WHERE workspace_id = $1 AND idempotency_key = $2),
			(SELECT count(*) FROM crypto_payment_requests WHERE workspace_id = $1 AND payer_address <> '' AND created_at > now() - interval '1 day')`,
			in.WorkspaceID, in.IdempotencyKey).Scan(&replay, &named); err != nil {
			return CryptoRequest{}, fmt.Errorf("economy: request to be paid: %w", err)
		}
		if !replay && named >= x.PayerRequestsPerDay {
			return CryptoRequest{}, ErrCryptoRequestLimit
		}
	}
	tag, err := tx.Exec(ctx, `INSERT INTO crypto_payment_requests (id, workspace_id, agent_id, network, chain_id, token, asset, pay_to,
		amount_minor, memo, expires_at, payer_address, created_by, idempotency_key, asset_name, asset_version)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16) ON CONFLICT (workspace_id, idempotency_key) DO NOTHING`,
		id, in.WorkspaceID, in.AgentID, in.Network, n.Chain.ID, money.USDC, n.USDC, payTo, in.AmountMinor, in.Memo, in.ExpiresAt,
		in.PayerAddress, in.CreatedBy, in.IdempotencyKey, assetName, assetVersion)
	if err != nil {
		return CryptoRequest{}, fmt.Errorf("economy: request to be paid: %w", err)
	}
	if tag.RowsAffected() == 0 {
		_ = tx.Rollback(ctx)
		var was CryptoRequest
		err := x.s.pool.QueryRow(ctx, `SELECT id FROM crypto_payment_requests WHERE workspace_id = $1 AND idempotency_key = $2`,
			in.WorkspaceID, in.IdempotencyKey).Scan(&was.ID)
		if err != nil {
			return CryptoRequest{}, fmt.Errorf("economy: request to be paid: %w", err)
		}
		if was, err = x.s.CryptoPaymentRequest(ctx, in.WorkspaceID, was.ID); err != nil {
			return CryptoRequest{}, err
		}
		if was.AgentID != in.AgentID || was.Network != in.Network || was.AmountMinor != in.AmountMinor || was.Memo != in.Memo ||
			!was.ExpiresAt.Equal(in.ExpiresAt.Truncate(time.Microsecond)) || was.PayerAddress != in.PayerAddress {
			return CryptoRequest{}, ErrCryptoRequestConflict
		}
		return was, nil
	}
	approval := ""
	if payerAgent != "" {
		var name string
		if err := tx.QueryRow(ctx, `SELECT name FROM agent_accounts WHERE id = $1`, in.AgentID).Scan(&name); err != nil {
			return CryptoRequest{}, fmt.Errorf("economy: request to be paid: %w", err)
		}
		trust, err := requesterTrust(ctx, tx, in.WorkspaceID)
		if err != nil {
			return CryptoRequest{}, err
		}
		mode, err := x.s.paymentMode(ctx, tx, payerWS, "stablecoin", Payee{Kind: "agent", ID: in.AgentID, Name: name}, "") // B62.7
		if err != nil {
			return CryptoRequest{}, fmt.Errorf("economy: request to be paid: %w", err)
		}
		approval = "apr_" + uuid.NewString()
		// No payee: the requester is another workspace's agent, never one this workspace's rules can allow for good. One
		// open approval per requester and payer (idx_agent_approvals_open on the requester in the fingerprint): a
		// request made while one waits is kept without another, and answered the same, so no agent fills another
		// owner's approvals nor learns from the answer whose the address is.
		tag, err := tx.Exec(ctx, `INSERT INTO agent_approvals (id, workspace_id, agent_id, fingerprint, amount_ulxc, reason, memo,
			expires_at, payment_request_id, currency, amount_minor, trust, mode)
			VALUES ($1, $2, $3, $4, 0, $5, $6, LEAST($7, now() + $8 * interval '1 microsecond'), $9, $10, $11, $12, $13)
			ON CONFLICT (agent_id, fingerprint) WHERE status IN ('pending', 'approved') DO NOTHING`,
			approval, payerWS, payerAgent, "crypto_request:"+in.AgentID,
			fmt.Sprintf("%s asks to be paid %s USDC on %s", name, usdcString(in.AmountMinor), in.Network), in.Memo,
			in.ExpiresAt, x.s.approvalLife().Microseconds(), id, money.USDC, in.AmountMinor, trust, mode)
		if err != nil {
			return CryptoRequest{}, fmt.Errorf("economy: request to be paid: the payer's approval: %w", err)
		}
		if tag.RowsAffected() == 0 {
			approval = ""
		} else if _, err := tx.Exec(ctx, `UPDATE crypto_payment_requests SET approval_id = $2 WHERE id = $1`, id, approval); err != nil {
			return CryptoRequest{}, fmt.Errorf("economy: request to be paid: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return CryptoRequest{}, fmt.Errorf("economy: request to be paid: %w", err)
	}
	if approval != "" {
		x.s.notifyApproval(payerWS, approval)
	}
	return x.s.CryptoPaymentRequest(ctx, in.WorkspaceID, id)
}

// requesterTrust is how far Talyvor trusts an agent of workspaceID, in the words an approval card shows (B45.24): the
// name the highest live identity or company check of its owner confirmed — never a Test provider's, as the payer is
// asked for money — or that it is not verified.
func requesterTrust(ctx context.Context, q pgxDB, workspaceID string) (string, error) {
	checks, err := readVerificationChecks(ctx, q, workspaceID)
	if err != nil {
		return "", err
	}
	_, live := reachedLevels(checks)
	name, at := "", VerificationLevel(0)
	for _, c := range checks {
		if c.Status == string(partners.StatusCompleted) && !c.Test && c.VerifiedName != "" && c.Level >= LevelIdentity && c.Level <= live && c.Level > at {
			name, at = c.VerifiedName, c.Level
		}
	}
	if name != "" {
		return "Verified agent of " + name, nil
	}
	return "Talyvor agent, owner not verified", nil
}

const cryptoRequestColumns = `id, workspace_id, agent_id, network, chain_id, token, asset, asset_name, asset_version, pay_to, amount_minor,
	memo, expires_at, payer_address, approval_id, overpayment, created_at`

// cryptoRequests reads the requests of workspaceID, of agentID and with id — each only when given — newest first,
// with their payments.
func (s *DualTokenStore) cryptoRequests(ctx context.Context, workspaceID, agentID, id string) ([]CryptoRequest, error) {
	if workspaceID == "" && id == "" {
		return []CryptoRequest{}, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+cryptoRequestColumns+` FROM crypto_payment_requests
		WHERE ($1 = '' OR workspace_id = $1) AND ($2 = '' OR agent_id = $2) AND ($3 = '' OR id = $3)
		ORDER BY created_at DESC, id LIMIT 200`, workspaceID, agentID, id)
	if err != nil {
		return nil, fmt.Errorf("economy: requests to be paid: %w", err)
	}
	out := []CryptoRequest{}
	byID := map[string]int{}
	var ids []string
	for rows.Next() {
		var r CryptoRequest
		var ws string
		if err := rows.Scan(&r.ID, &ws, &r.AgentID, &r.Network, &r.ChainID, &r.Token, &r.Asset, &r.AssetName, &r.AssetVersion, &r.PayTo,
			&r.AmountMinor, &r.Memo,
			&r.ExpiresAt, &r.PayerAddress, &r.ApprovalID, &r.Overpayment, &r.CreatedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("economy: requests to be paid: %w", err)
		}
		r.Payments = []CryptoRequestPayment{}
		byID[r.ID] = len(out)
		ids = append(ids, r.ID)
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("economy: requests to be paid: %w", err)
	}
	if len(ids) == 0 {
		return out, nil
	}
	prows, err := s.pool.Query(ctx, `SELECT p.request_id, m.tx_hash, m.counterparty, p.amount_minor, p.late, m.seen_at
		FROM crypto_payment_request_payments p JOIN chain_movements m ON m.id = p.movement_id
		WHERE p.request_id = ANY($1) ORDER BY m.seen_at, m.id`, ids)
	if err != nil {
		return nil, fmt.Errorf("economy: requests to be paid: %w", err)
	}
	defer prows.Close()
	for prows.Next() {
		var id string
		var p CryptoRequestPayment
		if err := prows.Scan(&id, &p.TxHash, &p.Counterparty, &p.AmountMinor, &p.Late, &p.SeenAt); err != nil {
			return nil, fmt.Errorf("economy: requests to be paid: %w", err)
		}
		r := &out[byID[id]]
		r.Payments = append(r.Payments, p)
		if p.Late {
			r.LateMinor += p.AmountMinor
		} else {
			r.ReceivedMinor += p.AmountMinor
		}
	}
	if err := prows.Err(); err != nil {
		return nil, fmt.Errorf("economy: requests to be paid: %w", err)
	}
	now := time.Now()
	for i := range out {
		out[i].fill(now)
	}
	return out, nil
}

// CryptoPaymentRequest is one of workspaceID's requests.
func (s *DualTokenStore) CryptoPaymentRequest(ctx context.Context, workspaceID, id string) (CryptoRequest, error) {
	rs, err := s.cryptoRequests(ctx, workspaceID, "", id)
	if err != nil {
		return CryptoRequest{}, err
	}
	if len(rs) == 0 {
		return CryptoRequest{}, ErrCryptoRequestNotFound
	}
	return rs[0], nil
}

// AgentCryptoPaymentRequests is agentID's requests, newest first.
func (s *DualTokenStore) AgentCryptoPaymentRequests(ctx context.Context, workspaceID, agentID string) ([]CryptoRequest, error) {
	return s.cryptoRequests(ctx, workspaceID, agentID, "")
}

// PublicCryptoPaymentRequest is a request as whoever holds its link sees it: what to pay, where, and whether it is
// still due — never whose workspace or agent it is, nor who was asked.
func (s *DualTokenStore) PublicCryptoPaymentRequest(ctx context.Context, id string) (CryptoRequest, error) {
	rs, err := s.cryptoRequests(ctx, "", "", id)
	if err != nil {
		return CryptoRequest{}, err
	}
	if len(rs) == 0 {
		return CryptoRequest{}, ErrCryptoRequestNotFound
	}
	r := rs[0]
	r.AgentID, r.PayerAddress, r.Overpayment, r.Payments = "", "", "", nil
	return r, nil
}

// DecideCryptoOverpayment records the owner's decision on an overpaid request: refund what was paid over, or keep it.
func (s *DualTokenStore) DecideCryptoOverpayment(ctx context.Context, workspaceID, id, decision, by string) (CryptoRequest, error) {
	if decision != "refund" && decision != "keep" {
		return CryptoRequest{}, fmt.Errorf("%w: decision is refund or keep", ErrCryptoRequest)
	}
	r, err := s.CryptoPaymentRequest(ctx, workspaceID, id)
	if err != nil {
		return r, err
	}
	if r.Status != "overpaid" {
		return r, fmt.Errorf("%w: only an overpaid request has an overpayment to decide", ErrCryptoRequest)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE crypto_payment_requests SET overpayment = $3 WHERE workspace_id = $1 AND id = $2`,
		workspaceID, id, decision); err != nil {
		return r, fmt.Errorf("economy: overpayment: %w", err)
	}
	if err := s.AppendAudit(ctx, workspaceID, by, "crypto.request.overpayment", map[string]any{"request_id": id, "decision": decision,
		"overpaid_minor": r.OverpaidMinor}); err != nil {
		return r, err
	}
	return s.CryptoPaymentRequest(ctx, workspaceID, id)
}

// ownAddressSQL is a condition true when own_addr is an address the workspace own_ws holds or has proved by what the
// ledger keeps (B54.19): one of its smart accounts, or a key or recovery signer of one; an address its owner proved they
// hold the key of; or the address it is paid out to. A query names both in its FROM, as (SELECT $n::text AS own_ws,
// $m::text AS own_addr) own. Its wallets at the money layer are isMoneyLayerAddress's.
const ownAddressSQL = `(EXISTS (SELECT 1 FROM agent_smart_accounts o WHERE o.workspace_id = own.own_ws
			AND lower(own.own_addr) IN (lower(o.address), lower(o.agent_signer), lower(o.recovery_address)))
		OR EXISTS (SELECT 1 FROM crypto_address_proofs o WHERE o.workspace_id = own.own_ws AND o.address = lower(own.own_addr))
		OR EXISTS (SELECT 1 FROM money_payout_details o WHERE o.workspace_id = own.own_ws AND o.address <> ''
			AND lower(o.address) = lower(own.own_addr)))`

// isMoneyLayerAddress is whether addr is the address of one of workspaceID's open USDC wallets at the money layer: its
// owner's or an agent's. The ledger keeps only the partner's reference for each, so the partner is asked.
func (s *DualTokenStore) isMoneyLayerAddress(ctx context.Context, workspaceID, addr string) (bool, error) {
	if s.moneyLayer == nil || addr == "" {
		return false, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT COALESCE(a.agent_id, ''), a.partner_account_ref FROM money_accounts a
		WHERE a.workspace_id = $1 AND a.currency = 'USDC' AND a.purpose IN ('agent', 'company') AND a.status = 'open'
			AND a.partner_account_ref <> '' AND a.parent_account_id IS NULL
			AND NOT EXISTS (SELECT 1 FROM money_accounts p WHERE p.workspace_id = a.workspace_id
				AND p.partner_account_ref = a.partner_account_ref AND p.purpose = 'partner' AND p.name = 'test')
		ORDER BY a.id`, workspaceID)
	if err != nil {
		return false, fmt.Errorf("economy: the workspace's wallets: %w", err)
	}
	type held struct{ agentID, ref string }
	wallets, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (held, error) {
		var h held
		return h, r.Scan(&h.agentID, &h.ref)
	})
	if err != nil {
		return false, fmt.Errorf("economy: the workspace's wallets: %w", err)
	}
	for _, w := range wallets {
		rt := agentWalletRoute(workspaceID, w.agentID, money.USDC)
		d, err := s.moneyLayerDetails(ctx, rt, w.agentID == "", w.ref)
		if err != nil {
			return false, fmt.Errorf("economy: the workspace's wallet %s: %w", w.ref, err)
		}
		if d.Address != "" && strings.EqualFold(d.Address, addr) {
			return true, nil
		}
	}
	return false, nil
}

// moneyLayerDetails is the details of the wallet ref at the money layer on rt: the owner's is an account (ownerWallet),
// an agent's a wallet (agentWalletIn).
func (s *DualTokenStore) moneyLayerDetails(ctx context.Context, rt money.Route, owner bool, ref string) (money.Details, error) {
	if owner {
		accounts, err := s.moneyLayer.Accounts(ctx, rt)
		if err != nil {
			return money.Details{}, err
		}
		return accounts.Details(ctx, ref)
	}
	wallets, err := s.moneyLayer.Wallets(ctx, rt)
	if err != nil {
		return money.Details{}, err
	}
	return wallets.Receive(ctx, ref)
}

// matchRequest matches deposit m, just posted, to the request it pays — or, reverse, takes back its match. The
// leader's Confirm is the one caller, network by network, so two deposits are never matched at once. paid is the
// request m paid in full, if it did (B48.52).
func (x *ChainIndexer) matchRequest(ctx context.Context, m chainMovement, reverse bool) (paid *CryptoRequest) {
	if m.direction != "in" || m.asset != money.USDC || !m.amount.IsInt64() {
		return nil
	}
	var err error
	var requestID string
	var late bool
	if reverse {
		_, err = x.s.pool.Exec(ctx, `DELETE FROM crypto_payment_request_payments WHERE movement_id = $1`, m.id)
	} else {
		// B54.19: nor do its wallets at the money layer, whose addresses only the partner knows: they are asked only
		// when a request naming no payer could take this deposit, and when they cannot be, no such request does.
		unnamed, fromOwn := false, false
		err = x.s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crypto_payment_requests WHERE workspace_id = $1 AND agent_id = $2
			AND network = $3 AND lower(asset) = lower($4) AND payer_address = '' AND amount_minor >= $5::bigint)`,
			m.workspaceID, m.agentID, m.network, m.token, m.amount.Int64()).Scan(&unnamed)
		if err == nil && unnamed {
			if fromOwn, err = x.s.isMoneyLayerAddress(ctx, m.workspaceID, m.counterparty); err != nil {
				slog.Warn("chain indexer: the workspace's wallets at the money layer were not read; the deposit pays no request naming no payer",
					"movement", m.id, "err", err)
				fromOwn, err = true, nil
			}
		}
		if err != nil {
			slog.Warn("chain indexer: a deposit was not matched to its request", "movement", m.id, "err", err)
			return nil
		}
		// A request naming this sender takes any amount (after its expiry, as late); one naming no payer takes only
		// what is due, exactly, before it expires — so a deposit that merely lands in the wallet pays nothing it does
		// not match. Unexpired first, naming the sender first, then the oldest. The workspace's own addresses pay none.
		err = x.s.pool.QueryRow(ctx, `
			WITH mv AS (SELECT seen_at FROM chain_movements WHERE id = $1),
			due AS (
				SELECT r.id, r.created_at, r.expires_at <= mv.seen_at AS late, lower(r.payer_address) = lower($6) AS named,
					r.amount_minor - COALESCE((SELECT sum(p.amount_minor) FROM crypto_payment_request_payments p
						WHERE p.request_id = r.id AND NOT p.late), 0) AS remaining
				FROM crypto_payment_requests r, mv, (SELECT $2::text AS own_ws, $6::text AS own_addr) own
				WHERE r.workspace_id = $2 AND r.agent_id = $3 AND r.network = $4 AND lower(r.asset) = lower($5)
					AND (r.payer_address = '' OR lower(r.payer_address) = lower($6))
					AND NOT `+ownAddressSQL+`)
			INSERT INTO crypto_payment_request_payments (movement_id, request_id, workspace_id, amount_minor, late)
			SELECT $1, id, $2, $7::bigint, late FROM due
			WHERE remaining > 0 AND (named OR (NOT $8 AND NOT late AND remaining = $7::bigint))
			ORDER BY late, named DESC, created_at, id LIMIT 1
			ON CONFLICT (movement_id) DO NOTHING
			RETURNING request_id, late`,
			m.id, m.workspaceID, m.agentID, m.network, m.token, m.counterparty, m.amount.Int64(), fromOwn).Scan(&requestID, &late)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // it pays no request, or was matched before
		}
	}
	if err == nil && requestID != "" && !late {
		// B48.52: the deposit that took what was received to the amount asked, or past it, paid the request.
		var r CryptoRequest
		err = x.s.pool.QueryRow(ctx, `SELECT r.id, r.amount_minor, COALESCE(sum(p.amount_minor) FILTER (WHERE NOT p.late), 0)::bigint
			FROM crypto_payment_requests r LEFT JOIN crypto_payment_request_payments p ON p.request_id = r.id
			WHERE r.id = $1 GROUP BY r.id`, requestID).Scan(&r.ID, &r.AmountMinor, &r.ReceivedMinor)
		if err == nil && r.ReceivedMinor >= r.AmountMinor && r.ReceivedMinor-m.amount.Int64() < r.AmountMinor {
			paid = &r
		}
	}
	if err != nil {
		// The deposit is posted either way; only its request does not show it.
		slog.Warn("chain indexer: a deposit was not matched to its request", "movement", m.id, "err", err)
	}
	return paid
}
