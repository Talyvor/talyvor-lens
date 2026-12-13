package economy

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// chat_backup.go — B68.25: THE ENCRYPTED KEY BACKUP STORE. ONE SEALED BACKUP PER PERSON, WHICH LENS CANNOT OPEN.
//
// The phone seals the person's chat keys and history with a key only the person holds (from their passkey where the
// phone supports it, else a recovery code they wrote down once), and Lens keeps the sealed bytes as they came, with a
// version. Restoring on a new phone needs that passkey or code, and the new phone must be one of the person's own live
// chat devices, which another of their devices approved (B68.21).
//
//   - A write names the version it was made over (0: none yet) and moves the version on; when another device wrote
//     first the write is ErrChatBackupStale (409), so the device fetches the latest, merges, and writes again.
//   - Deleting removes the sealed bytes at once and moves the version on, so a device that had not seen the delete
//     cannot bring an old backup back by writing over the version it knew.
//   - Only the person's own live chat devices write, read or delete it; every call counts against the device's
//     delivery rate limit (ChatDeliveryPerMinute).
//
// Logs count; they never carry the sealed bytes.

// ChatBackupMaxBytes is the largest sealed backup: under the root body cap (api.MaxRequestBody). A placeholder for
// Nicolai: the item gives no number.
const ChatBackupMaxBytes = 24 << 20

var (
	// ErrChatBackupTooLarge is a backup past ChatBackupMaxBytes.
	ErrChatBackupTooLarge = errors.New("economy: a chat backup is at most 24 MB")
	// ErrChatBackupStale is a write over a version that is no longer the latest.
	ErrChatBackupStale = errors.New("economy: another device wrote your chat backup first: fetch it, then write again")
	// ErrChatBackupNotFound is a person with no backup.
	ErrChatBackupNotFound = errors.New("economy: no chat backup")
)

// ChatBackup is a person's sealed backup and its version. Version is the latest even when there is no backup (0 when
// none was ever written), so a device knows what to write over.
type ChatBackup struct {
	Version int64  `json:"version"`
	Sealed  []byte `json:"-"`
}

// chatBackupVersion is userID's latest backup version, 0 when none was ever written.
func (s *DualTokenStore) chatBackupVersion(ctx context.Context, userID string) (int64, error) {
	var v int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE((SELECT version FROM chat_key_backups WHERE user_id = $1), 0)`, userID).Scan(&v)
	if err != nil {
		return 0, fmt.Errorf("economy: chat backup: %w", err)
	}
	return v, nil
}

// PutChatBackup stores sealed as userID's backup, written from their device deviceID over the version base, and
// answers the new version. When base is not the latest it answers ErrChatBackupStale with the latest version.
func (s *DualTokenStore) PutChatBackup(ctx context.Context, workspaceID, userID, deviceID string, base int64, sealed []byte) (int64, error) {
	if len(sealed) > ChatBackupMaxBytes {
		return 0, ErrChatBackupTooLarge
	}
	if len(sealed) == 0 || base < 0 {
		return 0, fmt.Errorf("%w: a backup is at least one byte, written over a version of 0 or more", ErrChatDeliveryInvalid)
	}
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil {
		return 0, err
	}
	if err := s.refuseWebChatDevice(ctx, deviceID); err != nil { // B68.55: only a phone restores the backup
		return 0, err
	}
	var v int64
	err := s.pool.QueryRow(ctx, `UPDATE chat_key_backups SET version = version + 1, sealed = $3, device_id = $4, workspace_id = $5, updated_at = now()
		WHERE user_id = $1 AND version = $2 RETURNING version`, userID, base, sealed, deviceID, workspaceID).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) && base == 0 {
		err = s.pool.QueryRow(ctx, `INSERT INTO chat_key_backups (user_id, workspace_id, version, sealed, device_id) VALUES ($1, $2, 1, $3, $4)
			ON CONFLICT (user_id) DO NOTHING RETURNING version`, userID, workspaceID, sealed, deviceID).Scan(&v)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		latest, verr := s.chatBackupVersion(ctx, userID)
		if verr != nil {
			return 0, verr
		}
		return latest, ErrChatBackupStale
	}
	if err != nil {
		return 0, fmt.Errorf("economy: chat backup: %w", err)
	}
	return v, nil
}

// GetChatBackup reads userID's backup for their device deviceID: ErrChatBackupNotFound, with the latest version, when
// there is none.
func (s *DualTokenStore) GetChatBackup(ctx context.Context, userID, deviceID string) (ChatBackup, error) {
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil {
		return ChatBackup{}, err
	}
	if err := s.refuseWebChatDevice(ctx, deviceID); err != nil { // B68.55: only a phone restores the backup
		return ChatBackup{}, err
	}
	var b ChatBackup
	err := s.pool.QueryRow(ctx, `SELECT version, sealed FROM chat_key_backups WHERE user_id = $1`, userID).Scan(&b.Version, &b.Sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return ChatBackup{}, ErrChatBackupNotFound
	}
	if err != nil {
		return ChatBackup{}, fmt.Errorf("economy: chat backup: %w", err)
	}
	if b.Sealed == nil {
		return ChatBackup{Version: b.Version}, ErrChatBackupNotFound
	}
	return b, nil
}

// DeleteChatBackup removes userID's backup, from their device deviceID, and answers the new version.
func (s *DualTokenStore) DeleteChatBackup(ctx context.Context, userID, deviceID string) (int64, error) {
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil {
		return 0, err
	}
	if err := s.refuseWebChatDevice(ctx, deviceID); err != nil { // B68.55: only a phone restores the backup
		return 0, err
	}
	var v int64
	err := s.pool.QueryRow(ctx, `UPDATE chat_key_backups SET version = version + 1, sealed = NULL, device_id = $2, updated_at = now()
		WHERE user_id = $1 AND sealed IS NOT NULL RETURNING version`, userID, deviceID).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		latest, verr := s.chatBackupVersion(ctx, userID)
		if verr != nil {
			return 0, verr
		}
		return latest, ErrChatBackupNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("economy: chat backup: %w", err)
	}
	return v, nil
}
