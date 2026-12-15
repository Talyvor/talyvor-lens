package economy

import (
	"cmp"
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
	"github.com/talyvor/lens/internal/nativepush"
	"github.com/talyvor/lens/internal/passkey"
)

// agent_crypto_schedules.go — B48.13: SCHEDULED, RECURRING AND BATCH SENDS FROM AN AGENT'S CRYPTO WALLET.
//
// A standing order (B30.18, run by B45.13's engine, RunAgentSchedules) may pay USDC out of the agent's smart account.
// The owner creates it as any schedule, signed (B28.477); each tick is then one B48.9 send by the agent's own key under
// the tick's key "schedule:<id>:<tick>", so a tick run twice pays once. Inside the owner's signed spend permission it
// pays on its own; a tick the permission does not allow waits for the owner instead of being refused
// (askOutsidePermission), as does the first tick to an address the workspace never paid. The owner's yes asks the gate
// again: it pays once the owner has signed a permission that allows it, and is refused otherwise. The destination is
// resolved again at every tick and must still be the address the order was signed for.
//
// A batch pays many recipients under one signature of the owner's, over every line as it resolved: each line is its
// own B48.9 send under the key "batch:<batch id>:<line>", judged by the gate on its own, so each pays once and fails
// alone — a line whose address does not resolve fails without a send, and the rest still pay. A retry under the
// batch's key carries every line on and pays nothing twice.
//
// shortcut: each line is its own transaction. Upgrade by sending a batch's lines as one user operation (executeBatch)
// once the gate and SettleAgentCryptoPayments judge and settle a payment of several transfers.

// CreateCryptoStandingOrder schedules fromAgentID to send amountMinor of USDC on network to `to` every hour, day, week or
// month, the first time at firstRunAt and the last on or before endAt (nil: until cancelled). `to` is anything a B48.9
// send takes; the address it resolves to now is the one every tick pays.
func (s *DualTokenStore) CreateCryptoStandingOrder(ctx context.Context, workspaceID, fromAgentID, to, network string, amountMinor int64,
	memo, every string, firstRunAt time.Time, endAt *time.Time) (AgentSchedule, error) {
	switch {
	case every != "hour" && every != "day" && every != "week" && every != "month":
		return AgentSchedule{}, fmt.Errorf("%w: every must be hour, day, week or month", ErrAgentRule)
	case endAt != nil && endAt.Before(firstRunAt):
		return AgentSchedule{}, fmt.Errorf("%w: end_at is before the first run", ErrAgentRule)
	case checkPaymentMemo(memo) != nil:
		return AgentSchedule{}, fmt.Errorf("%w: %w", ErrAgentRule, ErrPaymentMemo)
	}
	n, err := s.cryptoSendNetwork(network)
	if err != nil {
		return AgentSchedule{}, err
	}
	q, _, err := s.cryptoDestination(ctx, workspaceID, fromAgentID, n, CryptoSendRequest{To: to, Network: network, Token: money.USDC,
		AmountMinor: amountMinor})
	if err != nil {
		return AgentSchedule{}, err
	}
	id, keyed := keyedID(ctx, "sch_", "agent_schedule", workspaceID, fromAgentID)
	sc, err := scanAgentSchedule(s.pool.QueryRow(ctx, `
		INSERT INTO agent_payment_schedules (id, workspace_id, from_agent_id, to_crypto, crypto_address, network, amount_ulxc, amount_minor,
			currency, memo, every, next_run_at, end_at)
		SELECT $1, $2, f.id, $4, $5, $6, 0, $7, $8, $9, $10, $11, $12 FROM agent_accounts f WHERE f.id = $3 AND f.workspace_id = $2
		ON CONFLICT (id) DO NOTHING
		RETURNING `+agentScheduleColumns,
		id, workspaceID, fromAgentID, strings.TrimSpace(to), q.To, n.Name, amountMinor, money.USDC, memo, every, firstRunAt.UTC(), endAt))
	if keyed && errors.Is(err, pgx.ErrNoRows) {
		return s.earlierSchedule(ctx, workspaceID, AgentSchedule{ID: id, ToCrypto: strings.TrimSpace(to), Network: n.Name, AmountMinor: amountMinor,
			Currency: money.USDC, Memo: memo, Every: every})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return sc, ErrAgentNotFound
	}
	if err != nil {
		return sc, fmt.Errorf("economy: create crypto standing order: %w", err)
	}
	return sc, nil
}

// runCryptoTick sends sc's tick: paid (on its way or landed), awaiting_approval (the owner is asked), or refused. It
// never stalls the other schedules: a send that cannot be made is refused, and one made but not finished is carried
// on by carryOnCryptoSends.
func (s *DualTokenStore) runCryptoTick(ctx context.Context, workspaceID string, sc AgentSchedule) (outcome, sendID, detail string) {
	key := "schedule:" + sc.ID + ":" + sc.NextRunAt.UTC().Format(time.RFC3339)
	in := CryptoSendRequest{To: sc.ToCrypto, Network: sc.Network, Token: money.USDC, AmountMinor: sc.AmountMinor}
	n, err := s.cryptoSendNetwork(sc.Network)
	if err != nil {
		return "refused", "", err.Error()
	}
	had, err := s.scanCryptoSend(s.pool.QueryRow(ctx, `SELECT `+cryptoSendColumns+` FROM agent_crypto_sends
		WHERE workspace_id = $1 AND agent_id = $2 AND idempotency_key = $3`, workspaceID, sc.FromAgentID, key))
	if errors.Is(err, ErrCryptoSendNotFound) {
		// The name, saved name or person must still be the address the owner signed the order for.
		q, _, err := s.cryptoDestination(ctx, workspaceID, sc.FromAgentID, n, in)
		if err != nil {
			return "refused", "", err.Error()
		}
		if !strings.EqualFold(q.To, sc.CryptoAddress) {
			return "refused", "", fmt.Sprintf("%s now resolves to %s, not %s, the address this order was signed for", sc.ToCrypto, q.To, sc.CryptoAddress)
		}
	} else if err != nil {
		return "refused", "", err.Error()
	} else if had.ScheduleID != sc.ID {
		return "refused", "", "another send holds this tick's key"
	}
	c, err := s.sendAgentCrypto(ctx, workspaceID, sc.FromAgentID, "schedule:"+sc.ID, false, key, in, false, nil, cryptoSendFrom{scheduleID: sc.ID})
	if c.ID == "" {
		c = had
	}
	switch {
	case c.ID == "" && err != nil:
		return "refused", "", err.Error()
	case c.Status == "awaiting_owner":
		return "awaiting_approval", c.ID, cmp.Or(c.Reason, "a new address: the owner is asked first")
	case c.Status == "refused" || c.Status == "failed":
		return "refused", c.ID, c.Reason
	}
	return "paid", c.ID, c.Status
}

// refuseOrAsk ends c refused for err, a payment the owner's spend permission does not allow — unless c is a standing
// order's tick the owner has not yet answered: that one waits for them, with err as its reason.
func (s *DualTokenStore) refuseOrAsk(ctx context.Context, workspaceID string, c CryptoSend, err error) (CryptoSend, error) {
	if c.ScheduleID == "" || c.ApprovedBy != "" {
		return s.endCryptoSend(ctx, c, "refused", err.Error())
	}
	return s.askOutsidePermission(ctx, workspaceID, c, err)
}

// askOutsidePermission puts c back to wait for the owner, with why the permission does not allow it, and tells them.
// Nothing was kept for it: the gate allowed nothing.
func (s *DualTokenStore) askOutsidePermission(ctx context.Context, workspaceID string, c CryptoSend, why error) (CryptoSend, error) {
	reason := "outside the agent's spend permission: " + why.Error()
	if _, err := s.pool.Exec(ctx, `UPDATE agent_crypto_sends SET status = 'awaiting_owner', reason = $2, updated_at = now()
		WHERE id = $1 AND status = 'sending' AND signed_op = ''`, c.ID, reason); err != nil {
		return c, fmt.Errorf("economy: crypto send: %w", err)
	}
	c, err := s.cryptoSend(ctx, workspaceID, c.AgentID, c.ID)
	if err != nil || c.Status != "awaiting_owner" {
		return c, err
	}
	if err := s.AppendAudit(ctx, workspaceID, "agent:"+c.AgentID, "agent.crypto_send_asked", map[string]any{"send_id": c.ID,
		"schedule_id": c.ScheduleID, "reason": reason}); err != nil {
		return c, err
	}
	if s.nativePusher != nil {
		msg := nativepush.Message{Title: "Scheduled payment needs you", Body: "A scheduled payment of " + formatMinor(money.USDC, c.AmountMinor) +
			" to " + c.To + " is outside your agent's spend permission. Approve it once you have raised the permission, or decline it.",
			Data: map[string]string{"type": "crypto_send_outside_permission", "agent_id": c.AgentID, "send_id": c.ID, "workspace_id": workspaceID}}
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			s.pushDevices(ctx, workspaceID, msg)
		}()
	}
	return c, nil
}

// carryOnCryptoSends takes every scheduled or batched send still on its way a step further, each as reading it would.
//
// shortcut: the 100 longest waiting each run; upgrade with a lease per send if more are ever on their way at once.
func (s *DualTokenStore) carryOnCryptoSends(ctx context.Context) {
	if len(s.cryptoSendNets) == 0 || s.smartAccounts == nil {
		return
	}
	rows, err := s.pool.Query(ctx, `SELECT workspace_id, agent_id, id FROM agent_crypto_sends
		WHERE (schedule_id IS NOT NULL OR batch_id IS NOT NULL) AND status IN ('sending', 'sent') AND updated_at < now() - interval '30 seconds'
		ORDER BY updated_at LIMIT 100`)
	if err != nil {
		slog.Warn("agents: crypto sends on their way", slog.String("err", err.Error()))
		return
	}
	var due [][3]string
	for rows.Next() {
		var d [3]string
		if err := rows.Scan(&d[0], &d[1], &d[2]); err != nil {
			rows.Close()
			return
		}
		due = append(due, d)
	}
	rows.Close()
	for _, d := range due {
		if _, err := s.AgentCryptoSend(ctx, d[0], d[1], d[2]); err != nil {
			slog.Warn("agents: crypto send on its way", slog.String("send_id", d[2]), slog.String("err", err.Error()))
		}
	}
}

// CryptoBatchLine is one recipient of a batch.
type CryptoBatchLine struct {
	To          string `json:"to"`
	AmountMinor int64  `json:"amount_minor"`
}

// CryptoBatchRequest is a batch as the owner asks for it: one network, USDC, and its lines in order.
type CryptoBatchRequest struct {
	Network string            `json:"network"`
	Token   string            `json:"token"`
	Lines   []CryptoBatchLine `json:"lines"`
}

// CryptoBatchResult is one line and how it went: its quote before it is sent, then its send — or why it failed alone.
type CryptoBatchResult struct {
	Line        int              `json:"line"`
	To          string           `json:"to"`
	AmountMinor int64            `json:"amount_minor"`
	Status      string           `json:"status"` // quoted, or its send's status, or failed when it never became a send
	Reason      string           `json:"reason,omitempty"`
	Quote       *CryptoSendQuote `json:"quote,omitempty"`
	Send        *CryptoSend      `json:"send,omitempty"`
}

// CryptoBatch is a batch and its lines.
type CryptoBatch struct {
	ID          string              `json:"id"`
	AgentID     string              `json:"agent_id"`
	Network     string              `json:"network"`
	RequestedBy string              `json:"requested_by"`
	CreatedAt   time.Time           `json:"created_at"`
	Lines       []CryptoBatchResult `json:"lines"`
}

// batchLine is a line as it resolved: its quote, or why it cannot be sent.
type batchLine struct {
	CryptoBatchLine
	q   CryptoSendQuote
	err error
}

func (s *DualTokenStore) resolveBatch(ctx context.Context, workspaceID, agentID string, in CryptoBatchRequest) (CryptoSendNetwork, []batchLine, error) {
	n, err := s.cryptoSendNetwork(in.Network)
	switch {
	case err != nil:
		return n, nil, err
	case !strings.EqualFold(strings.TrimSpace(in.Token), money.USDC):
		return n, nil, fmt.Errorf("%w: agents send USDC", ErrCryptoSend)
	case len(in.Lines) == 0:
		return n, nil, fmt.Errorf("%w: a batch has at least one line", ErrCryptoSend)
	}
	lines := make([]batchLine, len(in.Lines))
	for i, l := range in.Lines {
		lines[i].CryptoBatchLine = l
		lines[i].q, _, lines[i].err = s.cryptoDestination(ctx, workspaceID, agentID, n, CryptoSendRequest{To: l.To, Network: n.Name,
			Token: money.USDC, AmountMinor: l.AmountMinor})
		switch {
		case lines[i].err == nil, errors.Is(lines[i].err, ErrCryptoSend), errors.Is(lines[i].err, ErrCryptoNameNotFound),
			errors.Is(lines[i].err, ErrPersonNotFound):
		default: // the agent has no account, or a lookup failed: nothing in the batch can be judged
			return n, nil, lines[i].err
		}
	}
	return n, lines, nil
}

// cryptoBatchPurpose binds the owner's one signature to the batch exactly as it will go: the agent, its key, the
// network, and every line's amount and the address it resolved to, or what was typed for a line that resolves to none.
func cryptoBatchPurpose(agentID, key, network string, lines []batchLine) string {
	fields := []string{agentID, key, network}
	for _, l := range lines {
		to := "!" + strings.TrimSpace(l.To)
		if l.err == nil {
			to = l.q.To
		}
		fields = append(fields, to, strconv.FormatInt(l.AmountMinor, 10))
	}
	return "crypto_batch:" + signedHash(fields...)
}

// cryptoBatchLinesHash is the batch as asked, so a retry under its key asks for the same lines.
func cryptoBatchLinesHash(in CryptoBatchRequest) string {
	fields := []string{in.Network}
	for _, l := range in.Lines {
		fields = append(fields, strings.TrimSpace(l.To), strconv.FormatInt(l.AmountMinor, 10))
	}
	return signedHash(fields...)
}

// CryptoBatchChallenge issues the one challenge the owner signs the batch in from agentID over, under key, with each
// line's quote or why it would fail, and the workspace's passkeys that may sign it.
func (s *DualTokenStore) CryptoBatchChallenge(ctx context.Context, workspaceID, agentID, key string, in CryptoBatchRequest) (challenge string,
	credentialIDs []string, lines []CryptoBatchResult, err error) {
	if key == "" || len(key) > 128 {
		return "", nil, nil, fmt.Errorf("%w: an Idempotency-Key of at most 128 characters", ErrCryptoSend)
	}
	n, resolved, err := s.resolveBatch(ctx, workspaceID, agentID, in)
	if err != nil {
		return "", nil, nil, err
	}
	lines = make([]CryptoBatchResult, len(resolved))
	for i, l := range resolved {
		lines[i] = CryptoBatchResult{Line: i, To: l.To, AmountMinor: l.AmountMinor, Status: "quoted"}
		if l.err != nil {
			lines[i].Status, lines[i].Reason = "failed", l.err.Error()
			continue
		}
		q := l.q
		lines[i].Quote = &q
	}
	keys, err := s.ListPasskeys(ctx, workspaceID)
	if err != nil {
		return "", nil, nil, err
	}
	credentialIDs = []string{}
	for _, k := range keys {
		credentialIDs = append(credentialIDs, k.CredentialID)
	}
	challenge, err = s.newChallenge(ctx, workspaceID, cryptoBatchPurpose(agentID, key, n.Name, resolved))
	return challenge, credentialIDs, lines, err
}

func batchLineKey(batchID string, line int) string {
	return "batch:" + batchID + ":" + strconv.Itoa(line)
}

// SendCryptoBatch sends every line of in from agentID's smart account at the owner's command, under one signature of
// theirs (a, over CryptoBatchChallenge's challenge) and once per idempotency key: asking again with the key carries the
// same batch on and pays nothing twice; a key used for another batch is refused. Each line pays once or fails alone.
func (s *DualTokenStore) SendCryptoBatch(ctx context.Context, workspaceID, agentID, by, key string, in CryptoBatchRequest,
	a *passkey.Assertion) (CryptoBatch, error) {
	if key == "" || len(key) > 128 {
		return CryptoBatch{}, fmt.Errorf("%w: an Idempotency-Key of at most 128 characters", ErrCryptoSend)
	}
	var id, linesHash string
	err := s.pool.QueryRow(ctx, `SELECT id, lines_hash FROM agent_crypto_batches WHERE workspace_id = $1 AND agent_id = $2 AND idempotency_key = $3`,
		workspaceID, agentID, key).Scan(&id, &linesHash)
	switch {
	case err == nil && linesHash != cryptoBatchLinesHash(in):
		return CryptoBatch{}, ErrIdempotencyKeyReused
	case err == nil:
		return s.carryOnBatch(ctx, workspaceID, agentID, by, id)
	case !errors.Is(err, pgx.ErrNoRows):
		return CryptoBatch{}, fmt.Errorf("economy: crypto batch: %w", err)
	}
	n, lines, err := s.resolveBatch(ctx, workspaceID, agentID, in)
	if err != nil {
		return CryptoBatch{}, err
	}
	id = "cbatch_" + uuid.NewString()
	if err := s.inTx(ctx, func(tx pgx.Tx) error {
		if err := s.authorizeSignedTx(ctx, tx, workspaceID, cryptoBatchPurpose(agentID, key, n.Name, lines), a, ErrCryptoSendUnsigned); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO agent_crypto_batches (id, workspace_id, agent_id, idempotency_key, network, lines_hash, requested_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (workspace_id, agent_id, idempotency_key) DO NOTHING`,
			id, workspaceID, agentID, key, n.Name, cryptoBatchLinesHash(in), by)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		for i, l := range lines {
			reason, to := "", l.q.To
			if l.err != nil {
				reason, to = l.err.Error(), ""
			}
			if _, err := tx.Exec(ctx, `INSERT INTO agent_crypto_batch_lines (batch_id, workspace_id, line, to_input, to_address, amount_minor, reason)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, workspaceID, i, strings.TrimSpace(l.To), to, l.AmountMinor, reason); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		if errors.Is(err, ErrCryptoSendUnsigned) || errors.Is(err, passkey.ErrInvalid) {
			return CryptoBatch{}, err
		}
		return CryptoBatch{}, fmt.Errorf("economy: crypto batch: %w", err)
	}
	// One asked at the same time under the same key is the batch.
	if err := s.pool.QueryRow(ctx, `SELECT id FROM agent_crypto_batches WHERE workspace_id = $1 AND agent_id = $2 AND idempotency_key = $3`,
		workspaceID, agentID, key).Scan(&id); err != nil {
		return CryptoBatch{}, fmt.Errorf("economy: crypto batch: %w", err)
	}
	if err := s.AppendAudit(ctx, workspaceID, "agent:"+agentID, "agent.crypto_batch", map[string]any{"batch_id": id, "network": n.Name,
		"lines": len(lines), "by": by}); err != nil {
		return CryptoBatch{}, err
	}
	return s.carryOnBatch(ctx, workspaceID, agentID, by, id)
}

// carryOnBatch sends each line of batch id not yet sent, and carries on each one sent, in order.
func (s *DualTokenStore) carryOnBatch(ctx context.Context, workspaceID, agentID, by, id string) (CryptoBatch, error) {
	b, err := s.cryptoBatch(ctx, workspaceID, agentID, id)
	if err != nil {
		return b, err
	}
	for i, l := range b.Lines {
		if l.Status == "failed" && l.Send == nil {
			continue // it never became a send: it fails alone
		}
		var c CryptoSend
		if l.Send != nil {
			c, err = s.AgentCryptoSend(ctx, workspaceID, agentID, l.Send.ID)
		} else {
			// The owner signed the address each line resolved to: a name that points elsewhere now sends nothing.
			c, err = s.sendBatchLine(ctx, workspaceID, agentID, by, b, l)
		}
		var reason string
		switch {
		case err == nil:
			b.Lines[i].Send, b.Lines[i].Status, b.Lines[i].Reason = &c, c.Status, c.Reason
			continue
		case c.ID != "": // sent, and carried on later: it pays once
			b.Lines[i].Send, b.Lines[i].Status = &c, c.Status
			continue
		case errors.Is(err, ErrCryptoSend), errors.Is(err, ErrCryptoNameNotFound), errors.Is(err, ErrPersonNotFound),
			errors.Is(err, ErrCryptoSendsOff), errors.Is(err, ErrIdempotencyKeyReused):
			reason = err.Error()
		default:
			return b, err
		}
		if _, err := s.pool.Exec(ctx, `UPDATE agent_crypto_batch_lines SET reason = $3 WHERE batch_id = $1 AND line = $2`, id, l.Line, reason); err != nil {
			return b, fmt.Errorf("economy: crypto batch: %w", err)
		}
		b.Lines[i].Status, b.Lines[i].Reason = "failed", reason
	}
	return b, nil
}

func (s *DualTokenStore) sendBatchLine(ctx context.Context, workspaceID, agentID, by string, b CryptoBatch, l CryptoBatchResult) (CryptoSend, error) {
	var address string
	if err := s.pool.QueryRow(ctx, `SELECT to_address FROM agent_crypto_batch_lines WHERE batch_id = $1 AND line = $2`, b.ID, l.Line).
		Scan(&address); err != nil {
		return CryptoSend{}, fmt.Errorf("economy: crypto batch: %w", err)
	}
	n, err := s.cryptoSendNetwork(b.Network)
	if err != nil {
		return CryptoSend{}, err
	}
	in := CryptoSendRequest{To: l.To, Network: b.Network, Token: money.USDC, AmountMinor: l.AmountMinor}
	q, _, err := s.cryptoDestination(ctx, workspaceID, agentID, n, in)
	if err != nil {
		return CryptoSend{}, err
	}
	if !strings.EqualFold(q.To, address) {
		return CryptoSend{}, fmt.Errorf("%w: %s now resolves to %s, not %s, the address you signed for", ErrCryptoSend, l.To, q.To, address)
	}
	return s.sendAgentCrypto(ctx, workspaceID, agentID, by, true, batchLineKey(b.ID, l.Line), in, false, nil, cryptoSendFrom{batchID: b.ID})
}

// cryptoBatch is batch id of agentID's as kept: each line, and the send it became.
func (s *DualTokenStore) cryptoBatch(ctx context.Context, workspaceID, agentID, id string) (CryptoBatch, error) {
	b := CryptoBatch{ID: id, AgentID: agentID, Lines: []CryptoBatchResult{}}
	err := s.pool.QueryRow(ctx, `SELECT network, requested_by, created_at FROM agent_crypto_batches WHERE id = $1 AND workspace_id = $2 AND agent_id = $3`,
		id, workspaceID, agentID).Scan(&b.Network, &b.RequestedBy, &b.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, ErrCryptoSendNotFound
	}
	if err != nil {
		return b, fmt.Errorf("economy: crypto batch: %w", err)
	}
	rows, err := s.pool.Query(ctx, `SELECT line, to_input, amount_minor, reason FROM agent_crypto_batch_lines WHERE batch_id = $1 ORDER BY line`, id)
	if err != nil {
		return b, fmt.Errorf("economy: crypto batch: %w", err)
	}
	for rows.Next() {
		var l CryptoBatchResult
		if err := rows.Scan(&l.Line, &l.To, &l.AmountMinor, &l.Reason); err != nil {
			rows.Close()
			return b, fmt.Errorf("economy: crypto batch: %w", err)
		}
		if l.Reason != "" {
			l.Status = "failed"
		}
		b.Lines = append(b.Lines, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return b, fmt.Errorf("economy: crypto batch: %w", err)
	}
	for i, l := range b.Lines {
		c, err := s.scanCryptoSend(s.pool.QueryRow(ctx, `SELECT `+cryptoSendColumns+` FROM agent_crypto_sends
			WHERE workspace_id = $1 AND agent_id = $2 AND idempotency_key = $3`, workspaceID, agentID, batchLineKey(id, l.Line)))
		switch {
		case errors.Is(err, ErrCryptoSendNotFound):
		case err != nil:
			return b, err
		case c.BatchID != id: // only a send this batch made is its line
		default:
			b.Lines[i].Send, b.Lines[i].Status = &c, c.Status
		}
	}
	return b, nil
}

// AgentCryptoBatch is one of agentID's batches, each line's send read again while it is on its way.
func (s *DualTokenStore) AgentCryptoBatch(ctx context.Context, workspaceID, agentID, id string) (CryptoBatch, error) {
	b, err := s.cryptoBatch(ctx, workspaceID, agentID, id)
	if err != nil {
		return b, err
	}
	for i, l := range b.Lines {
		if l.Send == nil {
			continue
		}
		c, err := s.AgentCryptoSend(ctx, workspaceID, agentID, l.Send.ID)
		if err != nil {
			return b, err
		}
		b.Lines[i].Send, b.Lines[i].Status = &c, c.Status
	}
	return b, nil
}
