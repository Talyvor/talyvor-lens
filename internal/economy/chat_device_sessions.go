package economy

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/passkey"
)

// chat_device_sessions.go — B50.73: A CALL NAMING A CHAT DEVICE PROVES IT HOLDS THAT DEVICE'S KEY.
//
// The person's session says who they are, never which of their devices is calling: any session of theirs could name
// any of their device ids. So a device opens a session of its own. It asks for a challenge, signs
// ChatDeviceSessionMessage over it and its id with its MLS signature key (Ed25519), the one it registered with (B68.21),
// and gets a token valid ChatDeviceSessionTTL. Every call that names the device — delivery, media, push, groups, group
// invites and the key backup — sends the token in ChatDeviceTokenHeader, and liveChatDevice refuses the call with
// ErrChatDeviceUnproven unless the token is that device's, unexpired. Lens keeps only the token's SHA-256. A revoked
// device's tokens answer nothing. Calls that carry the device's signature themselves (approving a new device or a web
// pairing, uploading key packages) need no token.

// ChatDeviceSessionTTL is how long a device's session token lasts before the device signs a new challenge.
const ChatDeviceSessionTTL = 15 * time.Minute

// ChatDeviceTokenHeader carries a device's session token on every call naming the device.
const ChatDeviceTokenHeader = "Chat-Device-Token" //nolint:gosec // G101: a header's name, not a credential

// ErrChatDeviceUnproven is a call naming a live device of the person's without that device's session token.
var ErrChatDeviceUnproven = errors.New("economy: this device's session is missing or has ended: open one with the device's key (POST /v1/chat/devices/{id}/session) and send its token in " + ChatDeviceTokenHeader)

// ChatDeviceSession is a device's session: its token, shown once, and when it ends.
type ChatDeviceSession struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

type chatDeviceTokenKey struct{}

// WithChatDeviceToken carries the device session token a call sent ("" for none) to the store.
func WithChatDeviceToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, chatDeviceTokenKey{}, token)
}

func chatDeviceTokenHash(ctx context.Context) []byte {
	token, _ := ctx.Value(chatDeviceTokenKey{}).(string)
	if token == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// ChatDeviceSessionMessage is what a device signs, with its MLS signature key, to open a session as deviceID over
// challenge.
func ChatDeviceSessionMessage(challenge, deviceID string) []byte {
	return []byte("talyvor-chat-device-session-v1:" + challenge + ":" + deviceID)
}

// chatDeviceSessionPurpose names the challenge userID's device deviceID opens a session over.
func chatDeviceSessionPurpose(userID, deviceID string) string {
	return "chat_device_session:" + userID + ":" + deviceID
}

// ChatDeviceSessionChallenge issues the challenge userID's live device deviceID signs, in workspaceID, to open a
// session. It counts against the device's delivery rate limit.
func (s *DualTokenStore) ChatDeviceSessionChallenge(ctx context.Context, workspaceID, userID, deviceID string) (string, error) {
	var ok bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat_devices WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL)`,
		deviceID, userID).Scan(&ok); err != nil {
		return "", fmt.Errorf("economy: chat device session: %w", err)
	}
	if !ok {
		return "", ErrChatDeviceNotFound
	}
	if err := s.countChatDeliveryCall(ctx, deviceID); err != nil {
		return "", err
	}
	return s.newChallenge(ctx, workspaceID, chatDeviceSessionPurpose(userID, deviceID))
}

// OpenChatDeviceSession opens a session for userID's live device deviceID with signature, by the device's own key over
// ChatDeviceSessionMessage(challenge, deviceID), spending challenge.
func (s *DualTokenStore) OpenChatDeviceSession(ctx context.Context, workspaceID, userID, deviceID, challenge string, signature []byte) (ChatDeviceSession, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ChatDeviceSession{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var key []byte
	err = tx.QueryRow(ctx, `SELECT signature_key FROM chat_devices WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL`, deviceID, userID).Scan(&key)
	if errors.Is(err, pgx.ErrNoRows) {
		return ChatDeviceSession{}, ErrChatDeviceNotFound
	}
	if err != nil {
		return ChatDeviceSession{}, fmt.Errorf("economy: chat device session: %w", err)
	}
	if err := s.countChatDeliveryCall(ctx, deviceID); err != nil {
		return ChatDeviceSession{}, err
	}
	if len(key) != ed25519.PublicKeySize || !ed25519.Verify(key, ChatDeviceSessionMessage(challenge, deviceID), signature) {
		return ChatDeviceSession{}, fmt.Errorf("%w: the signature is not this device's over this challenge", passkey.ErrInvalid)
	}
	if err := useChallenge(ctx, tx, workspaceID, chatDeviceSessionPurpose(userID, deviceID), challenge); err != nil {
		return ChatDeviceSession{}, err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return ChatDeviceSession{}, err
	}
	out := ChatDeviceSession{Token: "cdst_" + b64url.EncodeToString(raw)}
	sum := sha256.Sum256([]byte(out.Token))
	if _, err := tx.Exec(ctx, `DELETE FROM chat_device_sessions WHERE device_id = $1 AND expires_at <= now()`, deviceID); err != nil {
		return ChatDeviceSession{}, fmt.Errorf("economy: chat device session: %w", err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO chat_device_sessions (token_hash, device_id, expires_at) VALUES ($1, $2, now() + make_interval(secs => $3))
		RETURNING expires_at`, sum[:], deviceID, ChatDeviceSessionTTL.Seconds()).Scan(&out.ExpiresAt); err != nil {
		return ChatDeviceSession{}, fmt.Errorf("economy: chat device session: %w", err)
	}
	return out, tx.Commit(ctx)
}
