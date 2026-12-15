package economy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/redact"
)

// audit_chain.go — B40.5: AN APPEND-ONLY, HASH-CHAINED RECORD OF EVERY STEP, PER SUBJECT.
//
// Each subject (a payment request's id) has its own chain: entry n's hash is the SHA-256 of entry n-1's hash, n, the
// entry's kind and its JSON body, the first entry's previous hash being "". The table refuses UPDATE, DELETE and
// TRUNCATE (migration 0259), so an entry is never rewritten, and a chain exported per subject is checked on its own by
// VerifyAuditChain. B28.341: WalletAuditLog is every chain of a workspace at once, the wallet audit log B28.69 exports.

// ErrAuditChainBroken: an exported chain whose links do not hold.
var ErrAuditChainBroken = errors.New("economy: the record's hash chain is broken")

// AuditEntry is one link of a subject's chain.
type AuditEntry struct {
	Seq      int64  `json:"seq"`
	Kind     string `json:"kind"`
	Body     string `json:"body"` // the JSON exactly as hashed
	PrevHash string `json:"prev_hash"`
	Hash     string `json:"hash"`
}

func auditHash(prev string, seq int64, kind, body string) string {
	return sha256Hex(prev + "\n" + strconv.FormatInt(seq, 10) + "\n" + kind + "\n" + body)
}

// appendAudit adds one entry of kind to subject's chain inside tx, with body and the time it was written.
func appendAudit(ctx context.Context, tx pgx.Tx, workspaceID, subject, kind string, body map[string]any) error {
	body["at"] = time.Now().UTC().Format(time.RFC3339Nano)
	b, err := json.Marshal(redactAudit(body)) // a partner error can echo a credential; the chain keeps it forever
	if err != nil {
		return fmt.Errorf("economy: audit entry: %w", err)
	}
	// One writer per chain at a time, so two entries never take the same place.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('audit_chain:' || $1))`, subject); err != nil {
		return fmt.Errorf("economy: audit lock: %w", err)
	}
	var seq int64
	var prev string
	err = tx.QueryRow(ctx, `SELECT seq, hash FROM audit_chain WHERE workspace_id = $1 AND subject = $2 ORDER BY seq DESC LIMIT 1`,
		workspaceID, subject).Scan(&seq, &prev)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("economy: audit chain: %w", err)
	}
	seq++
	if _, err := tx.Exec(ctx, `INSERT INTO audit_chain (workspace_id, subject, seq, kind, body, prev_hash, hash) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		workspaceID, subject, seq, kind, string(b), prev, auditHash(prev, seq, kind, string(b))); err != nil {
		return fmt.Errorf("economy: audit entry: %w", err)
	}
	return nil
}

// AppendAuditTx is appendAudit for a caller outside this package, so its change and the entry commit together or not at all.
func AppendAuditTx(ctx context.Context, tx pgx.Tx, workspaceID, subject, kind string, body map[string]any) error {
	return appendAudit(ctx, tx, workspaceID, subject, kind, body)
}

// redactAudit returns v with redact.Secrets applied to every string in it.
func redactAudit(v any) any {
	switch t := v.(type) {
	case string:
		return redact.Secrets(t)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = redactAudit(x)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = redactAudit(x)
		}
		return out
	}
	return v
}

// AppendAudit adds one entry of kind to subject's chain, in a transaction of its own: the money layer's record of every
// call and every partner webhook (B46.3).
func (s *DualTokenStore) AppendAudit(ctx context.Context, workspaceID, subject, kind string, body map[string]any) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("economy: audit entry: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := appendAudit(ctx, tx, workspaceID, subject, kind, body); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// AuditRecord is subject's chain in workspaceID, first entry first.
func (s *DualTokenStore) AuditRecord(ctx context.Context, workspaceID, subject string) ([]AuditEntry, error) {
	rows, err := s.pool.Query(ctx, `SELECT seq, kind, body, prev_hash, hash FROM audit_chain WHERE workspace_id = $1 AND subject = $2 ORDER BY seq`,
		workspaceID, subject)
	if err != nil {
		return nil, fmt.Errorf("economy: audit chain: %w", err)
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.Seq, &e.Kind, &e.Body, &e.PrevHash, &e.Hash); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// VerifyAuditChain checks an exported chain: numbered 1, 2, 3 …, each entry linked to the one before and hashing to
// its own hash.
func VerifyAuditChain(entries []AuditEntry) error {
	prev := ""
	for i, e := range entries {
		switch {
		case e.Seq != int64(i+1):
			return fmt.Errorf("%w: entry %d is numbered %d", ErrAuditChainBroken, i+1, e.Seq)
		case e.PrevHash != prev:
			return fmt.Errorf("%w: entry %d does not follow entry %d", ErrAuditChainBroken, e.Seq, e.Seq-1)
		case auditHash(prev, e.Seq, e.Kind, e.Body) != e.Hash:
			return fmt.Errorf("%w: entry %d is not what was hashed", ErrAuditChainBroken, e.Seq)
		}
		prev = e.Hash
	}
	return nil
}

// WalletAuditRow is one entry of a workspace's audit log (B28.341): the entry with who asked for it and the money
// entry it posted pulled out of its body, "" where the body names none.
type WalletAuditRow struct {
	At       time.Time `json:"at"`
	Subject  string    `json:"subject"`
	Seq      int64     `json:"seq"`
	Kind     string    `json:"kind"`
	By       string    `json:"by"`
	EntryID  string    `json:"entry_id"`
	Body     string    `json:"body"`
	PrevHash string    `json:"prev_hash"`
	Hash     string    `json:"hash"`
}

// WalletAuditLog is every entry of every chain in workspaceID, oldest first, and whether each chain verifies: broken
// names the first chain that does not, "" when all do.
func (s *DualTokenStore) WalletAuditLog(ctx context.Context, workspaceID string) (rows []WalletAuditRow, broken string, err error) {
	q, err := s.pool.Query(ctx, `SELECT created_at, subject, seq, kind, COALESCE(body::jsonb->>'by', ''), COALESCE(body::jsonb->>'entry_id', ''),
		body, prev_hash, hash FROM audit_chain WHERE workspace_id = $1 ORDER BY created_at, subject, seq`, workspaceID)
	if err != nil {
		return nil, "", fmt.Errorf("economy: audit log: %w", err)
	}
	defer q.Close()
	rows = []WalletAuditRow{}
	chains := map[string][]AuditEntry{}
	var subjects []string
	for q.Next() {
		var r WalletAuditRow
		if err := q.Scan(&r.At, &r.Subject, &r.Seq, &r.Kind, &r.By, &r.EntryID, &r.Body, &r.PrevHash, &r.Hash); err != nil {
			return nil, "", fmt.Errorf("economy: audit log: %w", err)
		}
		rows = append(rows, r)
		if _, seen := chains[r.Subject]; !seen {
			subjects = append(subjects, r.Subject)
		}
		chains[r.Subject] = append(chains[r.Subject], AuditEntry{Seq: r.Seq, Kind: r.Kind, Body: r.Body, PrevHash: r.PrevHash, Hash: r.Hash})
	}
	if err := q.Err(); err != nil {
		return nil, "", fmt.Errorf("economy: audit log: %w", err)
	}
	for _, sub := range subjects {
		c := chains[sub]
		sort.Slice(c, func(i, j int) bool { return c[i].Seq < c[j].Seq })
		if err := VerifyAuditChain(c); err != nil {
			return rows, sub + ": " + err.Error(), nil
		}
	}
	return rows, "", nil
}
