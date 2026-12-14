package workspace

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// B17.1 — SYNTHETIC WORKSPACES: TEST ACCOUNTS THAT CAN NEVER TOUCH REAL MONEY OR REAL USERS.
//
// A synthetic workspace is created only by CreateSynthetic, which the operator-key routes call. It
// pools (so the harness exercises the pool), but its pooled answers live in a partition of their own
// (the proxy folds the flag into the request fingerprint), so it never shares with a real workspace
// in either direction. The flag is never cleared.

// markSyntheticSQL flips the flag and pooling on in ONE statement, after the workspace was
// registered with pooling OFF: a failure between the two leaves a workspace that shares nothing,
// never a real-looking one that pools.
const markSyntheticSQL = `UPDATE workspaces SET synthetic = true, cache_poolable = true, updated_at = NOW() WHERE id = $1`

const listSyntheticSQL = `SELECT id FROM workspaces WHERE synthetic AND active ORDER BY id`

// GetSynthetic reports whether wsID is a synthetic workspace, as recorded. Unlike GetCachePoolable it
// is not clamped on staleness: a synthetic workspace stays synthetic, and a stale cache already
// turns pooling off for everyone.
func (m *Manager) GetSynthetic(wsID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ws, ok := m.workspaces[wsID]
	return ok && ws.Synthetic
}

// CreateSynthetic registers a new synthetic workspace of accountType (business or personal; "" is a business). It
// refuses an id that already exists, so a real workspace can never be turned into a synthetic one.
func (m *Manager) CreateSynthetic(ctx context.Context, id, name, accountType string) error {
	if m.pool == nil {
		return errors.New("workspace: synthetic workspaces need the database")
	}
	if _, exists := m.GetWorkspace(id); exists {
		return fmt.Errorf("workspace: %s already exists", id)
	}
	var n int
	if err := m.pool.QueryRow(ctx, `SELECT count(*) FROM workspaces WHERE id = $1`, id).Scan(&n); err != nil {
		return fmt.Errorf("workspace: check %s: %w", id, err)
	}
	if n > 0 {
		return fmt.Errorf("workspace: %s already exists", id)
	}
	opts := []RegisterOption{WithCachePoolableChoice(false)}
	if accountType != "" {
		opts = append(opts, WithAccount(accountType, ""))
	}
	if err := m.RegisterWorkspace(ctx, Workspace{ID: id, Name: name, Active: true}, opts...); err != nil {
		return err
	}
	if _, err := m.pool.Exec(ctx, markSyntheticSQL, id); err != nil {
		return fmt.Errorf("workspace: mark %s synthetic: %w", id, err)
	}
	m.mu.Lock()
	if ws, ok := m.workspaces[id]; ok {
		ws.Synthetic, ws.CachePoolable = true, true
	}
	m.mu.Unlock()
	return nil
}

// ResolveSynthetic returns the active synthetic workspaces among named — every one, when named is empty —
// and, separately, the named ids that are not an active synthetic workspace. ONE query either way.
func (m *Manager) ResolveSynthetic(ctx context.Context, named []string) (ids, notSynthetic []string, err error) {
	if len(named) == 0 {
		ids, err = m.ListSynthetic(ctx)
		return ids, nil, err
	}
	if m.pool == nil {
		return nil, named, nil
	}
	if err := m.pool.QueryRow(ctx, `SELECT COALESCE(array_agg(id ORDER BY id), '{}') FROM workspaces
		WHERE id = ANY($1::text[]) AND synthetic AND active`, named).Scan(&ids); err != nil {
		return nil, nil, fmt.Errorf("workspace: resolve synthetic: %w", err)
	}
	found := make(map[string]bool, len(ids))
	for _, id := range ids {
		found[id] = true
	}
	for _, id := range named {
		if !found[id] {
			notSynthetic = append(notSynthetic, id)
		}
	}
	return ids, notSynthetic, nil
}

// ListSynthetic returns every active synthetic workspace, from the database.
func (m *Manager) ListSynthetic(ctx context.Context) ([]string, error) {
	if m.pool == nil {
		return nil, nil
	}
	rows, err := m.pool.Query(ctx, listSyntheticSQL)
	if err != nil {
		return nil, fmt.Errorf("workspace: list synthetic: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ErrNotSyntheticPerson: a person asked for a workspace that is not an active synthetic one.
var ErrNotSyntheticPerson = errors.New("workspace: only an active synthetic workspace is made a person here")

// SyntheticPersonIdentity is the identity people.identity holds for synthetic workspace id made a person.
func SyntheticPersonIdentity(id string) string { return "synthetic|" + id }

// MakeSyntheticPerson makes active synthetic workspace id a person (B68.81): a people row and a people_found row whose
// first account is id, every way of being found switched off. A tester is then found as an accepted contact's chat id
// (economy/people_found.go), and paid only once their own identity check passes, like anyone else. Its number is in
// +999, a country code no one is given, so it is never a number a real person signs up with. Any other workspace is
// ErrNotSyntheticPerson, and nothing is written.
func (m *Manager) MakeSyntheticPerson(ctx context.Context, id string) error {
	if m.pool == nil {
		return errors.New("workspace: synthetic people need the database")
	}
	identity := SyntheticPersonIdentity(id)
	for try := 0; ; try++ {
		n, err := rand.Int(rand.Reader, big.NewInt(1_000_000_000_000))
		if err != nil {
			return err
		}
		var personID string
		err = m.pool.QueryRow(ctx, `WITH ws AS (SELECT id FROM workspaces WHERE id = $1 AND synthetic AND active),
			pe AS (INSERT INTO people (id, phone, identity, phone_sandbox, phone_confirmed_at)
				SELECT 'synthetic_' || id, $2, $3, true, now() FROM ws RETURNING id)
			INSERT INTO people_found (person_id, person_key, first_workspace_id) SELECT id, $4, $1 FROM pe RETURNING person_id`,
			id, fmt.Sprintf("+999%012d", n), StoredIdentity(identity), PersonKey(identity)).Scan(&personID)
		var pgErr *pgconn.PgError
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrNotSyntheticPerson
		case errors.As(err, &pgErr) && pgErr.ConstraintName == "people_phone_key" && try < 3:
			continue // another tester drew the same number
		case err != nil:
			return fmt.Errorf("workspace: make %s a person: %w", id, err)
		}
		return nil
	}
}
