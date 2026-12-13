package economy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/talyvor/lens/internal/mlskeys"
	"github.com/talyvor/lens/internal/passkey"
)

// chat_devices.go — B68.21: DEVICES AND THE KEY DIRECTORY FOR ENCRYPTED CHATS (MLS, RFC 9420).
//
// Each person's chat devices are kept with their public halves only: the MLS signature key and credential. Lens never
// holds a private key and never reads a message. A person's first device is approved with the workspace's passkey or
// phone key; every later one only with a signature by one of the person's own live devices over a single-use challenge
// naming the new device's key (ChatDeviceApprovalMessage). Revoking a device is at once and unsigned. A device uploads
// MLS key packages, at most ChatKeyPackagesMax unclaimed, each read and checked against the device's own key
// (internal/mlskeys). Another person claims one package per device of someone they may chat with: a one-time package is
// handed out once (a row lock, SKIP LOCKED, so two claims at once never get the same one), then the device's last-resort
// package. Every device added or revoked moves the person's device list version, so the apps can tell a chat's members.

const (
	// ChatKeyPackagesMax is how many unclaimed key packages one device holds at most.
	ChatKeyPackagesMax = 100
	// ChatDirectoryPerMinute is how many reads of the directory (devices or a claim) one person makes a minute.
	ChatDirectoryPerMinute = 30
	chatKeyPackageMaxBytes = 8 << 10
	chatCredentialMaxBytes = 1 << 10
	chatDeviceNameMax      = 64
)

var (
	// ErrChatDeviceNotFound is no live device of this person by that id.
	ErrChatDeviceNotFound = errors.New("economy: no such chat device of yours")
	// ErrChatDeviceInvalid is a device or key package this directory does not take.
	ErrChatDeviceInvalid = errors.New("economy: chat device")
	// ErrChatDeviceTaken is a signature key or a credential another device, live or revoked, already has (B50.72).
	ErrChatDeviceTaken = errors.New("economy: this signature key or credential belongs to a device already: a new device needs keys and an identity of its own")
	// ErrChatDeviceApproval is a device added without the approval it needs.
	ErrChatDeviceApproval = errors.New("economy: a new chat device is approved with a signature by one of your devices, or with your passkey or the phone's key for your first")
	// ErrChatFirstDeviceKey is a first device of a workspace with no passkey or phone key to approve it.
	ErrChatFirstDeviceKey = errors.New("economy: add a passkey or the phone's key first: your first chat device is approved with one of them")
	// ErrChatKeyPackagesFull is an upload that would leave a device holding more than ChatKeyPackagesMax.
	ErrChatKeyPackagesFull = errors.New("economy: a chat device holds at most 100 key packages")
	// ErrChatPersonNotFound is someone the caller may not chat with, or nobody: either way the same answer.
	ErrChatPersonNotFound = errors.New("economy: nobody you can chat with by that id")
	// ErrChatDirectoryBusy is a person who read the directory ChatDirectoryPerMinute times in the last minute.
	ErrChatDirectoryBusy = errors.New("economy: too many reads of the key directory in the last minute: wait a moment")
)

// ChatDevice is one of a person's chat devices, as the person sees it.
type ChatDevice struct {
	ID               string     `json:"id"`
	Name             string     `json:"name"`
	Kind             string     `json:"kind"` // app (a phone), or web (a computer linked by scanning, B68.55)
	CipherSuite      uint16     `json:"ciphersuite"`
	SignatureKey     string     `json:"signature_key"` // base64url
	Credential       string     `json:"credential"`    // base64url, as serialised
	AddedAt          time.Time  `json:"added_at"`
	ApprovedWith     string     `json:"approved_with"` // passkey, device_key or chat_device
	ApprovedByDevice *string    `json:"approved_by_device,omitempty"`
	RevokedAt        *time.Time `json:"revoked_at,omitempty"`
	KeyPackagesHeld  int        `json:"key_packages_held"` // unclaimed one-time ones
	LastResort       bool       `json:"has_last_resort"`
}

// ChatDeviceList is a person's devices, revoked ones included, with the list's version.
type ChatDeviceList struct {
	Version int64        `json:"version"`
	Devices []ChatDevice `json:"devices"`
}

// ChatDeviceChallenge is what adding a device signs over: the challenge, and who may approve it.
type ChatDeviceChallenge struct {
	Challenge string `json:"challenge"`
	// First is a person with no live device: the passkey or phone key in CredentialIDs (or any phone key) approves.
	First         bool     `json:"first"`
	CredentialIDs []string `json:"credential_ids"`
	Devices       []string `json:"approving_devices"` // the person's live devices, one of which signs otherwise
}

// ChatDeviceApproval is an existing device's signature, by its MLS signature key, over ChatDeviceApprovalMessage.
type ChatDeviceApproval struct {
	DeviceID  string `json:"device_id"`
	Signature string `json:"signature"` // base64url
}

// ChatDeviceRegistration is a new device.
type ChatDeviceRegistration struct {
	Name         string
	CipherSuite  uint16
	SignatureKey []byte
	Credential   []byte
	Challenge    string
	Assertion    *passkey.Assertion  // the first device: the workspace's passkey or phone key
	Approval     *ChatDeviceApproval // every later one: one of the person's live devices
}

// ChatPeerDevice is one of another person's devices as a claim hands it out.
type ChatPeerDevice struct {
	DeviceID     string `json:"device_id"`
	CipherSuite  uint16 `json:"ciphersuite"`
	SignatureKey string `json:"signature_key"`
	Credential   string `json:"credential"`
	KeyPackage   string `json:"key_package,omitempty"` // base64url; "" when the device holds none, or on a read
	LastResort   bool   `json:"last_resort,omitempty"`
}

// ChatDirectoryEntry is a person's live devices and the list's version.
type ChatDirectoryEntry struct {
	UserID  string           `json:"user_id"`
	Version int64            `json:"version"`
	Devices []ChatPeerDevice `json:"devices"`
}

var b64url = base64.RawURLEncoding

// ChatDeviceApprovalMessage is what an existing device signs, with its MLS signature key (Ed25519), to approve the
// device whose signature key is newKey over challenge.
func ChatDeviceApprovalMessage(challenge string, newKey []byte) []byte {
	return []byte("talyvor-chat-device-v1:" + challenge + ":" + b64url.EncodeToString(newKey))
}

// chatDevicePurpose names the challenge adding userID's device with signatureKey is signed over.
func chatDevicePurpose(userID string, signatureKey []byte) string {
	h := sha256.Sum256(signatureKey)
	return "chat-device:" + userID + ":" + b64url.EncodeToString(h[:])
}

func checkChatKeys(suite uint16, signatureKey, credential []byte) error {
	switch {
	case !mlskeys.Supported(suite):
		return fmt.Errorf("%w: ciphersuite must be 1 or 3 (MLS with Ed25519)", ErrChatDeviceInvalid)
	case len(signatureKey) != ed25519.PublicKeySize:
		return fmt.Errorf("%w: signature_key must be an Ed25519 public key, base64url", ErrChatDeviceInvalid)
	case len(credential) > chatCredentialMaxBytes:
		return fmt.Errorf("%w: credential is longer than %d bytes", ErrChatDeviceInvalid, chatCredentialMaxBytes)
	}
	if err := mlskeys.ReadCredential(credential); err != nil {
		return fmt.Errorf("%w: credential must be an MLS basic credential, as serialised: %v", ErrChatDeviceInvalid, err)
	}
	return nil
}

// cleanDeviceName keeps a device's name to chatDeviceNameMax characters of printable text.
func cleanDeviceName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(name))
	if utf8.RuneCountInString(name) > chatDeviceNameMax {
		name = string([]rune(name)[:chatDeviceNameMax])
	}
	return name
}

// lockChatPerson holds userID's device lock until tx ends: one change to a person's devices at a time.
func lockChatPerson(ctx context.Context, tx pgx.Tx, userID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('chat_devices:' || $1, 0))`, userID)
	return err
}

// bumpChatDeviceList moves userID's device list version on, inside tx.
func bumpChatDeviceList(ctx context.Context, tx pgx.Tx, userID string) (int64, error) {
	var v int64
	err := tx.QueryRow(ctx, `INSERT INTO chat_device_lists (user_id, version) VALUES ($1, 1)
		ON CONFLICT (user_id) DO UPDATE SET version = chat_device_lists.version + 1, changed_at = now() RETURNING version`, userID).Scan(&v)
	return v, err
}

// ChatDeviceChallenge issues the challenge adding userID's device with signatureKey is signed over, in workspaceID.
func (s *DualTokenStore) ChatDeviceChallenge(ctx context.Context, workspaceID, userID string, signatureKey []byte) (ChatDeviceChallenge, error) {
	if len(signatureKey) != ed25519.PublicKeySize {
		return ChatDeviceChallenge{}, fmt.Errorf("%w: signature_key must be an Ed25519 public key, base64url", ErrChatDeviceInvalid)
	}
	out := ChatDeviceChallenge{CredentialIDs: []string{}, Devices: []string{}}
	rows, err := s.pool.Query(ctx, `SELECT id FROM chat_devices WHERE user_id = $1 AND revoked_at IS NULL ORDER BY added_at, id`, userID)
	if err != nil {
		return out, fmt.Errorf("economy: chat devices: %w", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return out, err
		}
		out.Devices = append(out.Devices, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	if out.First = len(out.Devices) == 0; out.First {
		keys, err := s.ListPasskeys(ctx, workspaceID)
		if err != nil {
			return out, err
		}
		for _, k := range keys {
			if k.RevokedAt == nil {
				out.CredentialIDs = append(out.CredentialIDs, k.CredentialID)
			}
		}
	}
	out.Challenge, err = s.newChallenge(ctx, workspaceID, chatDevicePurpose(userID, signatureKey))
	return out, err
}

// RegisterChatDevice adds userID's device, signed in to workspaceID, over in.Challenge: the first with in.Assertion by
// the workspace's passkey or phone key, every later one with in.Approval by one of userID's live devices.
func (s *DualTokenStore) RegisterChatDevice(ctx context.Context, workspaceID, userID string, in ChatDeviceRegistration) (ChatDevice, int64, error) {
	if err := checkChatKeys(in.CipherSuite, in.SignatureKey, in.Credential); err != nil {
		return ChatDevice{}, 0, err
	}
	if err := refuseIfLockedDown(ctx, s.pool, workspaceID); err != nil { // B41.116
		return ChatDevice{}, 0, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ChatDevice{}, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockChatPerson(ctx, tx, userID); err != nil {
		return ChatDevice{}, 0, fmt.Errorf("economy: chat devices: %w", err)
	}
	var live int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM chat_devices WHERE user_id = $1 AND revoked_at IS NULL`, userID).Scan(&live); err != nil {
		return ChatDevice{}, 0, fmt.Errorf("economy: chat devices: %w", err)
	}
	purpose := chatDevicePurpose(userID, in.SignatureKey)
	d := ChatDevice{Name: cleanDeviceName(in.Name), Kind: "app", CipherSuite: in.CipherSuite,
		SignatureKey: b64url.EncodeToString(in.SignatureKey), Credential: b64url.EncodeToString(in.Credential)}
	if live > 0 {
		if in.Approval == nil || in.Approval.DeviceID == "" {
			return ChatDevice{}, 0, ErrChatDeviceApproval
		}
		var key []byte
		// B68.55: only a phone's device approves; a linked computer never adds a device.
		err := tx.QueryRow(ctx, `SELECT signature_key FROM chat_devices WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL AND kind = 'app'`,
			in.Approval.DeviceID, userID).Scan(&key)
		if errors.Is(err, pgx.ErrNoRows) {
			return ChatDevice{}, 0, fmt.Errorf("%w: not one of your live devices on a phone", passkey.ErrInvalid)
		}
		if err != nil {
			return ChatDevice{}, 0, fmt.Errorf("economy: chat devices: %w", err)
		}
		sig, err := b64url.DecodeString(in.Approval.Signature)
		if err != nil || !ed25519.Verify(key, ChatDeviceApprovalMessage(in.Challenge, in.SignatureKey), sig) {
			return ChatDevice{}, 0, fmt.Errorf("%w: the approving device's signature does not verify over this challenge and key", passkey.ErrInvalid)
		}
		if err := useChallenge(ctx, tx, workspaceID, purpose, in.Challenge); err != nil {
			return ChatDevice{}, 0, err
		}
		d.ApprovedWith, d.ApprovedByDevice = "chat_device", &in.Approval.DeviceID
	} else {
		var keys int
		if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM workspace_passkeys WHERE workspace_id = $1 AND removed_at IS NULL AND revoked_at IS NULL)
			+ (SELECT count(*) FROM workspace_device_keys WHERE workspace_id = $1 AND revoked_at IS NULL)`, workspaceID).Scan(&keys); err != nil {
			return ChatDevice{}, 0, fmt.Errorf("economy: passkeys: %w", err)
		}
		if keys == 0 {
			return ChatDevice{}, 0, ErrChatFirstDeviceKey
		}
		if in.Assertion == nil {
			return ChatDevice{}, 0, ErrChatDeviceApproval
		}
		if err := s.spendAssertion(ctx, tx, workspaceID, purpose, *in.Assertion); err != nil {
			return ChatDevice{}, 0, err
		}
		d.ApprovedWith = map[bool]string{true: "device_key", false: "passkey"}[in.Assertion.DeviceID != ""]
	}
	id, err := randomID("cdev_")
	if err != nil {
		return ChatDevice{}, 0, err
	}
	d.ID = id
	err = tx.QueryRow(ctx, `INSERT INTO chat_devices (id, user_id, workspace_id, name, ciphersuite, signature_key, credential, approved_with, approved_by_device)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING added_at`,
		d.ID, userID, workspaceID, d.Name, int(d.CipherSuite), in.SignatureKey, in.Credential, d.ApprovedWith, d.ApprovedByDevice).Scan(&d.AddedAt)
	if pe := (*pgconn.PgError)(nil); errors.As(err, &pe) && pe.Code == "23505" {
		return ChatDevice{}, 0, ErrChatDeviceTaken
	}
	if err != nil {
		return ChatDevice{}, 0, fmt.Errorf("economy: chat devices: %w", err)
	}
	v, err := bumpChatDeviceList(ctx, tx, userID)
	if err != nil {
		return ChatDevice{}, 0, fmt.Errorf("economy: chat devices: %w", err)
	}
	if err := appendAudit(ctx, tx, workspaceID, d.ID, "chat_device_added", map[string]any{"approved_with": d.ApprovedWith}); err != nil {
		return ChatDevice{}, 0, err
	}
	return d, v, tx.Commit(ctx)
}

// randomID is prefix and 16 random bytes, base64url.
func randomID(prefix string) (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return prefix + b64url.EncodeToString(raw), nil
}

// ListChatDevices reads userID's devices, oldest first, revoked ones included.
func (s *DualTokenStore) ListChatDevices(ctx context.Context, userID string) (ChatDeviceList, error) {
	out := ChatDeviceList{Devices: []ChatDevice{}}
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE((SELECT version FROM chat_device_lists WHERE user_id = $1), 0)`, userID).Scan(&out.Version); err != nil {
		return out, fmt.Errorf("economy: chat devices: %w", err)
	}
	rows, err := s.pool.Query(ctx, `SELECT d.id, d.name, d.kind, d.ciphersuite, d.signature_key, d.credential, d.added_at, d.approved_with,
			d.approved_by_device, d.revoked_at,
			(SELECT count(*) FROM chat_key_packages p WHERE p.device_id = d.id AND p.claimed_at IS NULL AND NOT p.last_resort AND p.not_after > now()),
			EXISTS (SELECT 1 FROM chat_key_packages p WHERE p.device_id = d.id AND p.last_resort AND p.not_after > now())
		FROM chat_devices d WHERE d.user_id = $1 ORDER BY d.added_at, d.id`, userID)
	if err != nil {
		return out, fmt.Errorf("economy: chat devices: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var d ChatDevice
		var suite uint16
		var key, cred []byte
		if err := rows.Scan(&d.ID, &d.Name, &d.Kind, &suite, &key, &cred, &d.AddedAt, &d.ApprovedWith, &d.ApprovedByDevice, &d.RevokedAt,
			&d.KeyPackagesHeld, &d.LastResort); err != nil {
			return out, err
		}
		d.CipherSuite, d.SignatureKey, d.Credential = suite, b64url.EncodeToString(key), b64url.EncodeToString(cred)
		out.Devices = append(out.Devices, d)
	}
	return out, rows.Err()
}

// RevokeChatDevice revokes userID's device deviceID at once, with no signature: it approves nothing more, its
// unclaimed key packages are dropped and the device list version moves on. Revoking it again changes nothing. Revoking
// the person's last phone device revokes their linked computers with it (B68.55).
func (s *DualTokenStore) RevokeChatDevice(ctx context.Context, userID, deviceID string) (ChatDeviceList, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ChatDeviceList{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockChatPerson(ctx, tx, userID); err != nil {
		return ChatDeviceList{}, fmt.Errorf("economy: chat devices: %w", err)
	}
	var workspaceID string
	var revokedAt *time.Time
	err = tx.QueryRow(ctx, `SELECT workspace_id, revoked_at FROM chat_devices WHERE id = $1 AND user_id = $2 FOR UPDATE`,
		deviceID, userID).Scan(&workspaceID, &revokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ChatDeviceList{}, ErrChatDeviceNotFound
	}
	if err != nil {
		return ChatDeviceList{}, fmt.Errorf("economy: chat devices: %w", err)
	}
	if revokedAt == nil {
		if _, err := tx.Exec(ctx, `UPDATE chat_devices SET revoked_at = now() WHERE id = $1`, deviceID); err != nil {
			return ChatDeviceList{}, fmt.Errorf("economy: chat devices: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM chat_key_packages WHERE device_id = $1 AND claimed_at IS NULL`, deviceID); err != nil {
			return ChatDeviceList{}, fmt.Errorf("economy: chat devices: %w", err)
		}
		if _, err := bumpChatDeviceList(ctx, tx, userID); err != nil {
			return ChatDeviceList{}, fmt.Errorf("economy: chat devices: %w", err)
		}
		if err := appendAudit(ctx, tx, workspaceID, deviceID, "chat_device_revoked", map[string]any{}); err != nil {
			return ChatDeviceList{}, err
		}
		// B68.55: with the person's last phone go their linked computers, in the same move of the list version.
		if _, err := revokeWebDevicesWithoutPhone(ctx, tx, workspaceID, userID); err != nil {
			return ChatDeviceList{}, fmt.Errorf("economy: chat devices: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return ChatDeviceList{}, err
	}
	return s.ListChatDevices(ctx, userID)
}

// UploadChatKeyPackages keeps packages for userID's live device deviceID, byte for byte as sent. Each must be an MLS
// key package framed as an MLSMessage, as the phone's native/mls sends it (B68.80), signed by that device's own key, with its credential and cipher suite, still within its lifetime; a last-resort one replaces
// the device's last. Refused whole when any one is not, or when the device would then hold more than
// ChatKeyPackagesMax unclaimed. held is how many unclaimed packages it holds after.
func (s *DualTokenStore) UploadChatKeyPackages(ctx context.Context, userID, deviceID string, packages [][]byte) (held int, err error) {
	if len(packages) == 0 || len(packages) > ChatKeyPackagesMax {
		return 0, fmt.Errorf("%w: send 1 to %d key packages", ErrChatDeviceInvalid, ChatKeyPackagesMax)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var workspaceID string
	var suite uint16
	var key, cred []byte
	err = tx.QueryRow(ctx, `SELECT workspace_id, ciphersuite, signature_key, credential FROM chat_devices
		WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL FOR UPDATE`, deviceID, userID).Scan(&workspaceID, &suite, &key, &cred)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrChatDeviceNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("economy: chat key packages: %w", err)
	}
	read := make([]mlskeys.KeyPackage, len(packages))
	lastResorts := 0
	for i, b := range packages {
		if len(b) > chatKeyPackageMaxBytes {
			return 0, fmt.Errorf("%w: key package %d is longer than %d bytes", ErrChatDeviceInvalid, i, chatKeyPackageMaxBytes)
		}
		kp, err := mlskeys.ReadKeyPackageMessage(b)
		switch {
		case err != nil:
			return 0, fmt.Errorf("%w: key package %d: %v", ErrChatDeviceInvalid, i, err)
		case kp.CipherSuite != suite || !bytes.Equal(kp.SignatureKey, key) || !bytes.Equal(kp.Credential, cred):
			return 0, fmt.Errorf("%w: key package %d is not this device's: its cipher suite, signature key and credential must be the device's", ErrChatDeviceInvalid, i)
		case !kp.NotAfter.After(time.Now()):
			return 0, fmt.Errorf("%w: key package %d has expired", ErrChatDeviceInvalid, i)
		}
		if kp.LastResort {
			lastResorts++
		}
		read[i] = kp
	}
	if lastResorts > 1 {
		return 0, fmt.Errorf("%w: send at most one last-resort key package", ErrChatDeviceInvalid)
	}
	if lastResorts == 1 {
		if _, err := tx.Exec(ctx, `DELETE FROM chat_key_packages WHERE device_id = $1 AND last_resort`, deviceID); err != nil {
			return 0, fmt.Errorf("economy: chat key packages: %w", err)
		}
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM chat_key_packages WHERE device_id = $1 AND claimed_at IS NULL`, deviceID).Scan(&held); err != nil {
		return 0, fmt.Errorf("economy: chat key packages: %w", err)
	}
	if held+len(packages) > ChatKeyPackagesMax {
		return 0, ErrChatKeyPackagesFull
	}
	for i, b := range packages {
		if _, err := tx.Exec(ctx, `INSERT INTO chat_key_packages (device_id, workspace_id, key_package, last_resort, not_after) VALUES ($1, $2, $3, $4, $5)`,
			deviceID, workspaceID, b, read[i].LastResort, read[i].NotAfter); err != nil {
			return 0, fmt.Errorf("economy: chat key packages: %w", err)
		}
	}
	return held + len(packages), tx.Commit(ctx)
}

// countDirectoryRead counts one read of the directory by userID, and is ErrChatDirectoryBusy once userID made
// ChatDirectoryPerMinute in the last minute. Counted in the database under a per-person lock, so it holds across
// replicas, and committed whatever the read then answers.
func (s *DualTokenStore) countDirectoryRead(ctx context.Context, workspaceID, userID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('chat_directory:' || $1, 0))`, userID); err != nil {
		return fmt.Errorf("economy: chat directory: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM chat_directory_reads WHERE user_id = $1 AND read_at < now() - interval '1 hour'`, userID); err != nil {
		return fmt.Errorf("economy: chat directory: %w", err)
	}
	var recent int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM chat_directory_reads WHERE user_id = $1 AND read_at > now() - interval '1 minute'`,
		userID).Scan(&recent); err != nil {
		return fmt.Errorf("economy: chat directory: %w", err)
	}
	if recent >= ChatDirectoryPerMinute {
		return ErrChatDirectoryBusy
	}
	if _, err := tx.Exec(ctx, `INSERT INTO chat_directory_reads (user_id, workspace_id) VALUES ($1, $2)`, userID, workspaceID); err != nil {
		return fmt.Errorf("economy: chat directory: %w", err)
	}
	return tx.Commit(ctx)
}

// ChatDirectory reads target's live devices and their list's version for caller, signed in to workspaceID; with claim,
// one key package per device too: a one-time package no other claim has had, else the device's last-resort one. Only
// for a person caller may chat with (mayChat; ErrChatPersonNotFound otherwise, as for nobody), and rate limited per
// caller. ref names the person by their id (cp_…, B68.23), or caller by their own user id.
func (s *DualTokenStore) ChatDirectory(ctx context.Context, workspaceID, caller, ref string, claim bool) (ChatDirectoryEntry, error) {
	if err := s.countDirectoryRead(ctx, workspaceID, caller); err != nil {
		return ChatDirectoryEntry{}, err
	}
	target, err := chatTargetUser(ctx, s.pool, ref)
	if err != nil {
		return ChatDirectoryEntry{}, err
	}
	ok, err := mayChat(ctx, s.pool, caller, target)
	if err == nil && !ok {
		ok, err = chatJoinAsked(ctx, s.pool, caller, target, nil) // B68.38: they asked to join caller's chat by a link
	}
	if err != nil || !ok {
		return ChatDirectoryEntry{}, errors.Join(err, ErrChatPersonNotFound)
	}
	out := ChatDirectoryEntry{UserID: ref, Devices: []ChatPeerDevice{}}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT version FROM chat_device_lists WHERE user_id = $1), 0)`, target).Scan(&out.Version); err != nil {
		return out, fmt.Errorf("economy: chat directory: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT id, ciphersuite, signature_key, credential FROM chat_devices
		WHERE user_id = $1 AND revoked_at IS NULL ORDER BY added_at, id`, target)
	if err != nil {
		return out, fmt.Errorf("economy: chat directory: %w", err)
	}
	for rows.Next() {
		var d ChatPeerDevice
		var suite uint16
		var key, cred []byte
		if err := rows.Scan(&d.DeviceID, &suite, &key, &cred); err != nil {
			rows.Close()
			return out, err
		}
		d.CipherSuite, d.SignatureKey, d.Credential = suite, b64url.EncodeToString(key), b64url.EncodeToString(cred)
		out.Devices = append(out.Devices, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	if claim {
		for i := range out.Devices {
			var id int64
			var kp []byte
			// SKIP LOCKED: a package another claim holds is passed over, never waited for and handed out again.
			err := tx.QueryRow(ctx, `SELECT id, key_package FROM chat_key_packages
				WHERE device_id = $1 AND claimed_at IS NULL AND NOT last_resort AND not_after > now()
				ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED`, out.Devices[i].DeviceID).Scan(&id, &kp)
			switch {
			case err == nil:
				if _, err := tx.Exec(ctx, `UPDATE chat_key_packages SET claimed_at = now(), claimed_by = $2 WHERE id = $1`, id, caller); err != nil {
					return out, fmt.Errorf("economy: chat directory: %w", err)
				}
			case errors.Is(err, pgx.ErrNoRows):
				err = tx.QueryRow(ctx, `SELECT key_package FROM chat_key_packages WHERE device_id = $1 AND last_resort AND not_after > now()
					ORDER BY id DESC LIMIT 1`, out.Devices[i].DeviceID).Scan(&kp)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return out, fmt.Errorf("economy: chat directory: %w", err)
				}
				out.Devices[i].LastResort = err == nil
			default:
				return out, fmt.Errorf("economy: chat directory: %w", err)
			}
			if len(kp) > 0 {
				out.Devices[i].KeyPackage = b64url.EncodeToString(kp)
			}
		}
	}
	return out, tx.Commit(ctx)
}
