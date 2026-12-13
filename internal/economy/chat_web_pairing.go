package economy

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/talyvor/lens/internal/passkey"
)

// chat_web_pairing.go — B68.55: THE WEB AS A LINKED CHAT DEVICE, ADDED BY SCANNING WITH THE PHONE.
//
// The web, signed in as the person, makes a fresh MLS key pair and asks for a pairing: a one-time id, valid
// ChatWebPairingTTL, kept with the web's public key and credential. The web shows the id and its key in a QR code. The
// person's phone scans it, reads the pairing (the device, where it asked from, when) and approves it with a signature
// by its own chat device over ChatWebLinkMessage, which names the pairing id and the web's key. Only then is the web
// registered as a chat device of the person's (B68.21), of kind "web"; the phone's device adds it to the person's
// groups with Commits, never Lens. A pairing links once; an expired one links never.
//
// A web device is never the person's only one: a pairing is refused to a person with no device on a phone, only a
// phone's device approves (a pairing, or a new device of B68.21), and revoking the person's last phone device revokes
// their web devices with it. A web device never reads, writes or deletes the key backup (B68.25).

// ChatWebPairingTTL is how long a pairing can be approved: the QR code's 2 minutes.
const ChatWebPairingTTL = 2 * time.Minute

const chatWebWhereMax = 64

var (
	// ErrChatWebPairingNotFound is no pairing of this person's by that id: someone else's answers the same.
	ErrChatWebPairingNotFound = errors.New("economy: no such pairing of yours")
	// ErrChatWebPairingGone is a pairing that already linked, or whose 2 minutes are over.
	ErrChatWebPairingGone = errors.New("economy: this code was used or has expired: show a new one on the computer and scan it again")
	// ErrChatWebNeedsPhone is a person with no chat device on a phone: a computer is only linked from one.
	ErrChatWebNeedsPhone = errors.New("economy: a computer is linked from your phone: open Talyvor on your phone first")
	// ErrChatWebDeviceBackup is a web device reaching for the key backup, which only a phone restores.
	ErrChatWebDeviceBackup = errors.New("economy: a linked computer can't read, write or delete your chat backup: only your phone can")
)

// ChatWebPairing is a pairing as the web that asked and the phone that scans it read it.
type ChatWebPairing struct {
	ID           string    `json:"pairing_id"`
	SignatureKey string    `json:"signature_key"` // base64url: the web's key, which the QR code also holds
	Device       string    `json:"device"`        // the browser and computer, from the asking device
	Where        string    `json:"where"`         // the address it asked from, as Lens saw it; "" when unknown
	AskedAt      time.Time `json:"asked_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	Status       string    `json:"status"`              // waiting, linked or expired
	DeviceID     string    `json:"device_id,omitempty"` // the web device, once linked
}

// ChatWebPairingRequest is the web's fresh MLS keys, and the device and address it asked from.
type ChatWebPairingRequest struct {
	CipherSuite  uint16
	SignatureKey []byte
	Credential   []byte
	Device       string
	Where        string
}

// ChatWebLinkMessage is what the phone's chat device signs, with its MLS signature key (Ed25519), to link the web
// whose signature key is webKey under pairingID.
func ChatWebLinkMessage(pairingID string, webKey []byte) []byte {
	return []byte("talyvor-chat-web-link-v1:" + pairingID + ":" + b64url.EncodeToString(webKey))
}

func pairingStatus(usedAt *time.Time, expiresAt time.Time) string {
	switch {
	case usedAt != nil:
		return "linked"
	case !expiresAt.After(time.Now()):
		return "expired"
	}
	return "waiting"
}

// CreateChatWebPairing starts linking the web userID is signed in to in workspaceID as one of their chat devices.
func (s *DualTokenStore) CreateChatWebPairing(ctx context.Context, workspaceID, userID string, in ChatWebPairingRequest) (ChatWebPairing, error) {
	if err := checkChatKeys(in.CipherSuite, in.SignatureKey, in.Credential); err != nil {
		return ChatWebPairing{}, err
	}
	if err := refuseIfLockedDown(ctx, s.pool, workspaceID); err != nil {
		return ChatWebPairing{}, err
	}
	var phones int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM chat_devices WHERE user_id = $1 AND revoked_at IS NULL AND kind = 'app'`,
		userID).Scan(&phones); err != nil {
		return ChatWebPairing{}, fmt.Errorf("economy: chat web pairing: %w", err)
	}
	if phones == 0 {
		return ChatWebPairing{}, ErrChatWebNeedsPhone
	}
	where := cleanDeviceName(in.Where)
	if len([]rune(where)) > chatWebWhereMax {
		where = string([]rune(where)[:chatWebWhereMax])
	}
	id, err := randomID("cwp_")
	if err != nil {
		return ChatWebPairing{}, err
	}
	p := ChatWebPairing{ID: id, SignatureKey: b64url.EncodeToString(in.SignatureKey), Device: cleanDeviceName(in.Device), Where: where, Status: "waiting"}
	// The person's pairings that can no longer link are dropped as a new one is asked for: nothing reads them again.
	if _, err := s.pool.Exec(ctx, `DELETE FROM chat_web_pairings WHERE user_id = $1 AND used_at IS NULL AND expires_at < now()`, userID); err != nil {
		return ChatWebPairing{}, fmt.Errorf("economy: chat web pairing: %w", err)
	}
	err = s.pool.QueryRow(ctx, `INSERT INTO chat_web_pairings (id, user_id, workspace_id, ciphersuite, signature_key, credential, device, asked_from, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now() + make_interval(secs => $9)) RETURNING asked_at, expires_at`,
		p.ID, userID, workspaceID, int(in.CipherSuite), in.SignatureKey, in.Credential, p.Device, p.Where, ChatWebPairingTTL.Seconds()).Scan(&p.AskedAt, &p.ExpiresAt)
	if err != nil {
		return ChatWebPairing{}, fmt.Errorf("economy: chat web pairing: %w", err)
	}
	return p, nil
}

// GetChatWebPairing reads userID's pairing pairingID: for the web that waits on it and the phone that scanned it.
func (s *DualTokenStore) GetChatWebPairing(ctx context.Context, userID, pairingID string) (ChatWebPairing, error) {
	p := ChatWebPairing{ID: pairingID}
	var key []byte
	var usedAt *time.Time
	var deviceID *string
	err := s.pool.QueryRow(ctx, `SELECT signature_key, device, asked_from, asked_at, expires_at, used_at, device_id
		FROM chat_web_pairings WHERE id = $1 AND user_id = $2`, pairingID, userID).Scan(&key, &p.Device, &p.Where, &p.AskedAt, &p.ExpiresAt, &usedAt, &deviceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ChatWebPairing{}, ErrChatWebPairingNotFound
	}
	if err != nil {
		return ChatWebPairing{}, fmt.Errorf("economy: chat web pairing: %w", err)
	}
	p.SignatureKey, p.Status = b64url.EncodeToString(key), pairingStatus(usedAt, p.ExpiresAt)
	if deviceID != nil {
		p.DeviceID = *deviceID
	}
	return p, nil
}

// ApproveChatWebPairing links the web of userID's pairing pairingID as their chat device, approved by approval: a
// signature by one of their live phone devices over ChatWebLinkMessage. Once only, and only within the pairing's time.
func (s *DualTokenStore) ApproveChatWebPairing(ctx context.Context, userID, pairingID string, approval ChatDeviceApproval) (ChatDevice, int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ChatDevice{}, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockChatPerson(ctx, tx, userID); err != nil {
		return ChatDevice{}, 0, fmt.Errorf("economy: chat web pairing: %w", err)
	}
	var workspaceID, name string
	var suite uint16
	var webKey, cred []byte
	var usedAt *time.Time
	var live bool
	err = tx.QueryRow(ctx, `SELECT workspace_id, ciphersuite, signature_key, credential, device, used_at, expires_at > now()
		FROM chat_web_pairings WHERE id = $1 AND user_id = $2 FOR UPDATE`, pairingID, userID).Scan(&workspaceID, &suite, &webKey, &cred, &name, &usedAt, &live)
	if errors.Is(err, pgx.ErrNoRows) {
		return ChatDevice{}, 0, ErrChatWebPairingNotFound
	}
	if err != nil {
		return ChatDevice{}, 0, fmt.Errorf("economy: chat web pairing: %w", err)
	}
	if usedAt != nil || !live {
		return ChatDevice{}, 0, ErrChatWebPairingGone
	}
	if err := refuseIfLockedDown(ctx, s.pool, workspaceID); err != nil {
		return ChatDevice{}, 0, err
	}
	var phoneKey []byte
	err = tx.QueryRow(ctx, `SELECT signature_key FROM chat_devices WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL AND kind = 'app'`,
		approval.DeviceID, userID).Scan(&phoneKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return ChatDevice{}, 0, fmt.Errorf("%w: not one of your live devices on a phone", passkey.ErrInvalid)
	}
	if err != nil {
		return ChatDevice{}, 0, fmt.Errorf("economy: chat web pairing: %w", err)
	}
	sig, err := b64url.DecodeString(approval.Signature)
	if err != nil || !ed25519.Verify(phoneKey, ChatWebLinkMessage(pairingID, webKey), sig) {
		return ChatDevice{}, 0, fmt.Errorf("%w: the phone's signature does not verify over this pairing and the computer's key", passkey.ErrInvalid)
	}
	id, err := randomID("cdev_")
	if err != nil {
		return ChatDevice{}, 0, err
	}
	d := ChatDevice{ID: id, Name: name, Kind: "web", CipherSuite: suite, SignatureKey: b64url.EncodeToString(webKey),
		Credential: b64url.EncodeToString(cred), ApprovedWith: "chat_device", ApprovedByDevice: &approval.DeviceID}
	err = tx.QueryRow(ctx, `INSERT INTO chat_devices (id, user_id, workspace_id, name, ciphersuite, signature_key, credential, approved_with, approved_by_device, kind)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'chat_device', $8, 'web') RETURNING added_at`,
		d.ID, userID, workspaceID, d.Name, int(suite), webKey, cred, approval.DeviceID).Scan(&d.AddedAt)
	if pe := (*pgconn.PgError)(nil); errors.As(err, &pe) && pe.Code == "23505" {
		return ChatDevice{}, 0, ErrChatDeviceTaken
	}
	if err != nil {
		return ChatDevice{}, 0, fmt.Errorf("economy: chat web pairing: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE chat_web_pairings SET used_at = now(), device_id = $2, approved_by_device = $3 WHERE id = $1`,
		pairingID, d.ID, approval.DeviceID); err != nil {
		return ChatDevice{}, 0, fmt.Errorf("economy: chat web pairing: %w", err)
	}
	v, err := bumpChatDeviceList(ctx, tx, userID)
	if err != nil {
		return ChatDevice{}, 0, fmt.Errorf("economy: chat web pairing: %w", err)
	}
	if err := appendAudit(ctx, tx, workspaceID, d.ID, "chat_web_device_linked", map[string]any{"approved_by_device": approval.DeviceID}); err != nil {
		return ChatDevice{}, 0, err
	}
	return d, v, tx.Commit(ctx)
}

// revokeWebDevicesWithoutPhone revokes userID's live web devices, inside tx, once they have no live phone device left:
// a linked computer is never the only device. It answers how many it revoked.
func revokeWebDevicesWithoutPhone(ctx context.Context, tx pgx.Tx, workspaceID, userID string) (int, error) {
	rows, err := tx.Query(ctx, `UPDATE chat_devices SET revoked_at = now()
		WHERE user_id = $1 AND kind = 'web' AND revoked_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM chat_devices WHERE user_id = $1 AND kind = 'app' AND revoked_at IS NULL)
		RETURNING id`, userID)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err := tx.Exec(ctx, `DELETE FROM chat_key_packages WHERE device_id = $1 AND claimed_at IS NULL`, id); err != nil {
			return 0, err
		}
		if err := appendAudit(ctx, tx, workspaceID, id, "chat_device_revoked", map[string]any{"with_last_phone": true}); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// refuseWebChatDevice is ErrChatWebDeviceBackup when deviceID is a linked web device.
func (s *DualTokenStore) refuseWebChatDevice(ctx context.Context, deviceID string) error {
	var web bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat_devices WHERE id = $1 AND kind = 'web')`, deviceID).Scan(&web); err != nil {
		return fmt.Errorf("economy: chat backup: %w", err)
	}
	if web {
		return ErrChatWebDeviceBackup
	}
	return nil
}
