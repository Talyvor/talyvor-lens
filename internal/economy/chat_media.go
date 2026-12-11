package economy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
)

// chat_media.go — B68.24: THE ENCRYPTED MEDIA STORE. PHOTOS, FILES AND VOICE NOTES LENS CANNOT OPEN.
//
// The phone encrypts each photo, file or voice note with a fresh key and sends that key inside the chat's encrypted
// message (B68.22), so Lens holds only ciphertext. It keeps no name, type or size beyond the byte count.
//
//   - A person's own live chat device uploads up to ChatMediaMaxBytes, answered with an id and a fetch token; Lens
//     keeps only the token's SHA-256.
//   - An application message names the media it carries (PostChatMessage's media), only media its sender's person
//     uploaded. A device fetches media by id and token only when it was a member of a group for a message that named
//     it, or uploaded it; a device of a person who blocked the uploader does not (B68.23).
//   - Media are kept ChatMediaRetention, then deleted (SweepChatDelivery).
//   - A person keeps at most ChatMediaPerPersonBytes at once, uploads under way included at the size they reserved;
//     every call counts against the device's delivery rate limit (ChatDeliveryPerMinute).
//
// Logs count; they never carry a ciphertext, a group, an id or who sent what to whom.

const (
	// ChatMediaMaxBytes is the largest photo, file or voice note one upload carries, as ciphertext.
	ChatMediaMaxBytes = 100 << 20
	// ChatMediaPerPersonBytes is the most media one person's devices keep at once.
	ChatMediaPerPersonBytes = 1 << 30
	// ChatMediaRetention is how long Lens keeps a photo, file or voice note.
	ChatMediaRetention = 30 * 24 * time.Hour
	// ChatMediaPerMessage is the most media one message names.
	ChatMediaPerMessage = 32
	// chatMediaChunk is how much of an upload one row holds.
	chatMediaChunk = 1 << 20
)

var (
	// ErrChatMediaTooLarge is an upload past ChatMediaMaxBytes.
	ErrChatMediaTooLarge = errors.New("economy: a photo, file or voice note is at most 100 MB")
	// ErrChatMediaStorageFull is an upload that would take the person past ChatMediaPerPersonBytes.
	ErrChatMediaStorageFull = errors.New("economy: your chat media storage is full: media go 30 days after they were sent")
	// ErrChatMediaNotFound is no such media, a wrong token, or media past ChatMediaRetention: the same answer.
	ErrChatMediaNotFound = errors.New("economy: no such media")
)

// ChatMediaUploaded is what an upload answers: the id and token a message carries for its readers.
type ChatMediaUploaded struct {
	ID    string `json:"id"`
	Token string `json:"token"` // base64url; Lens keeps only its SHA-256
	Bytes int64  `json:"bytes"`
}

// chatMediaUsed is how many bytes of media userID's devices hold now: those stored, and those under way within the
// hour at the size they reserved.
func chatMediaUsed(ctx context.Context, tx pgx.Tx, userID string) (int64, error) {
	var used int64
	err := tx.QueryRow(ctx, `SELECT COALESCE(sum(m.bytes), 0) FROM chat_media m JOIN chat_devices d ON d.id = m.device_id
		WHERE d.user_id = $1 AND m.created_at > $2 AND (m.stored OR m.created_at > $3)`,
		userID, time.Now().Add(-ChatMediaRetention), time.Now().Add(-time.Hour)).Scan(&used)
	if err != nil {
		return 0, fmt.Errorf("economy: chat media: %w", err)
	}
	return used, nil
}

// UploadChatMedia stores body, ciphertext from userID's device deviceID, and answers its id and fetch token. declared
// is the body's length when the caller knows it (else -1): the upload reserves that much of the person's storage, or
// ChatMediaMaxBytes when it does not say, before a byte is read. Each chunk is written on its own as it arrives, so a
// slow upload holds no database connection while it waits; the media is fetchable once stored.
func (s *DualTokenStore) UploadChatMedia(ctx context.Context, userID, deviceID string, body io.Reader, declared int64) (up ChatMediaUploaded, err error) {
	if declared > ChatMediaMaxBytes {
		return ChatMediaUploaded{}, ErrChatMediaTooLarge
	}
	if declared == 0 {
		return ChatMediaUploaded{}, fmt.Errorf("%w: an upload is at least one byte", ErrChatDeliveryInvalid)
	}
	reserve := declared
	if reserve < 0 {
		reserve = ChatMediaMaxBytes
	}
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil {
		return ChatMediaUploaded{}, err
	}
	id, err := randomID("cmed_")
	if err != nil {
		return ChatMediaUploaded{}, err
	}
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		return ChatMediaUploaded{}, err
	}
	hash := sha256.Sum256(token)
	if err := s.reserveChatMedia(ctx, userID, deviceID, id, hash[:], reserve); err != nil {
		return ChatMediaUploaded{}, err
	}
	defer func() {
		if err != nil { // an upload that did not finish leaves nothing; the sweep takes any this misses
			_, _ = s.pool.Exec(context.WithoutCancel(ctx), `DELETE FROM chat_media WHERE id = $1 AND NOT stored`, id)
		}
	}()
	var total int64
	buf := make([]byte, chatMediaChunk)
	limited := io.LimitReader(body, reserve+1)
	for n := 0; ; n++ {
		read, rerr := io.ReadFull(limited, buf)
		if read > 0 {
			total += int64(read)
			if total > reserve {
				return ChatMediaUploaded{}, ErrChatMediaTooLarge
			}
			if _, err := s.pool.Exec(ctx, `INSERT INTO chat_media_chunks (media_id, n, data) VALUES ($1, $2, $3)`, id, n, buf[:read]); err != nil {
				return ChatMediaUploaded{}, fmt.Errorf("economy: chat media: %w", err)
			}
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
		if rerr != nil {
			return ChatMediaUploaded{}, fmt.Errorf("economy: chat media: reading the upload: %w", rerr)
		}
	}
	if total == 0 {
		return ChatMediaUploaded{}, fmt.Errorf("%w: an upload is at least one byte", ErrChatDeliveryInvalid)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE chat_media SET bytes = $2, stored = true WHERE id = $1`, id, total); err != nil {
		return ChatMediaUploaded{}, fmt.Errorf("economy: chat media: %w", err)
	}
	return ChatMediaUploaded{ID: id, Token: b64url.EncodeToString(token), Bytes: total}, nil
}

// reserveChatMedia records the upload id under way, holding reserve bytes of userID's storage, or answers
// ErrChatMediaStorageFull. One person's reservations are made one at a time, so two at once cannot both take the room
// left for one.
func (s *DualTokenStore) reserveChatMedia(ctx context.Context, userID, deviceID, id string, tokenHash []byte, reserve int64) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('chat_media:' || $1, 0))`, userID); err != nil {
		return fmt.Errorf("economy: chat media: %w", err)
	}
	used, err := chatMediaUsed(ctx, tx, userID)
	if err != nil {
		return err
	}
	if used+reserve > ChatMediaPerPersonBytes {
		return ErrChatMediaStorageFull
	}
	if _, err := tx.Exec(ctx, `INSERT INTO chat_media (id, device_id, token_hash, bytes) VALUES ($1, $2, $3, $4)`, id, deviceID, tokenHash, reserve); err != nil {
		return fmt.Errorf("economy: chat media: %w", err)
	}
	return tx.Commit(ctx)
}

// nameChatMedia records, inside PostChatMessage's tx, that the application message seq in groupID names media: each
// one userID's devices uploaded and Lens still keeps.
func nameChatMedia(ctx context.Context, tx pgx.Tx, userID string, groupID []byte, seq int64, media []string) error {
	if len(media) > ChatMediaPerMessage {
		return fmt.Errorf("%w: a message names at most %d media", ErrChatDeliveryInvalid, ChatMediaPerMessage)
	}
	for _, id := range media {
		tag, err := tx.Exec(ctx, `INSERT INTO chat_media_groups (media_id, group_id, seq)
			SELECT m.id, $2, $3 FROM chat_media m JOIN chat_devices d ON d.id = m.device_id
			WHERE m.id = $1 AND d.user_id = $4 AND m.stored AND m.created_at > $5
			ON CONFLICT DO NOTHING`, id, groupID, seq, userID, time.Now().Add(-ChatMediaRetention))
		if err != nil {
			return fmt.Errorf("economy: chat media: %w", err)
		}
		if tag.RowsAffected() == 0 {
			var dup bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat_media_groups WHERE media_id = $1 AND group_id = $2 AND seq = $3)`,
				id, groupID, seq).Scan(&dup); err != nil {
				return fmt.Errorf("economy: chat media: %w", err)
			}
			if !dup {
				return fmt.Errorf("%w: a message names only media you uploaded, within 30 days", ErrChatDeliveryInvalid)
			}
		}
	}
	return nil
}

// FetchChatMedia hands userID's device deviceID the media id, by its token: begin is called once with the byte count,
// before any byte, and the ciphertext is written to the writer it returns. The device must have uploaded it, or have
// been a member of a group for a message that named it (and its person not have blocked the uploader's).
func (s *DualTokenStore) FetchChatMedia(ctx context.Context, userID, deviceID, id, token string, begin func(bytes int64) io.Writer) error {
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil {
		return err
	}
	var bytes int64
	var hash []byte
	var uploader, uploaderUser string
	err := s.pool.QueryRow(ctx, `SELECT m.bytes, m.token_hash, m.device_id, d.user_id FROM chat_media m JOIN chat_devices d ON d.id = m.device_id
		WHERE m.id = $1 AND m.stored AND m.created_at > $2`, id, time.Now().Add(-ChatMediaRetention)).Scan(&bytes, &hash, &uploader, &uploaderUser)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrChatMediaNotFound
	}
	if err != nil {
		return fmt.Errorf("economy: chat media: %w", err)
	}
	if uploader != deviceID {
		var ok bool
		err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat_media_groups g JOIN chat_group_members gm ON gm.group_id = g.group_id
			WHERE g.media_id = $1 AND gm.device_id = $2 AND g.seq > gm.joined_seq AND (gm.left_seq IS NULL OR g.seq <= gm.left_seq))
			AND NOT EXISTS (SELECT 1 FROM chat_blocks WHERE blocker_id = $3 AND blocked_id = $4)`, id, deviceID, userID, uploaderUser).Scan(&ok)
		if err != nil {
			return fmt.Errorf("economy: chat media: %w", err)
		}
		if !ok {
			return ErrChatNotMember
		}
	}
	raw, err := b64url.DecodeString(token)
	sum := sha256.Sum256(raw)
	if err != nil || subtle.ConstantTimeCompare(sum[:], hash) != 1 {
		return ErrChatMediaNotFound
	}
	w := begin(bytes)
	chunks := int((bytes + chatMediaChunk - 1) / chatMediaChunk)
	for n := range chunks {
		var data []byte
		if err := s.pool.QueryRow(ctx, `SELECT data FROM chat_media_chunks WHERE media_id = $1 AND n = $2`, id, n).Scan(&data); err != nil {
			return fmt.Errorf("economy: chat media: %w", err)
		}
		if _, err := w.Write(data); err != nil {
			return fmt.Errorf("economy: chat media: writing: %w", err)
		}
	}
	return nil
}

// sweepChatMedia deletes the media older than ChatMediaRetention, and uploads never stored after an hour, with their
// chunks; it answers how many.
func (s *DualTokenStore) sweepChatMedia(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM chat_media WHERE created_at < $1 OR (NOT stored AND created_at < $2)`,
		time.Now().Add(-ChatMediaRetention), time.Now().Add(-time.Hour))
	if err != nil {
		return 0, fmt.Errorf("economy: chat media sweep: %w", err)
	}
	return tag.RowsAffected(), nil
}
