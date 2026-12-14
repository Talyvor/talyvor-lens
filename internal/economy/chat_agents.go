package economy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/mlskeys"
)

// chat_agents.go — B68.39: AN AGENT AS A MEMBER OF AN ENCRYPTED GROUP (Talyvor Chat Phase 3).
//
// An agent joins a chat only when its owner, a member of the chat, adds it — not an admin, not anyone else. Lens makes
// the agent one chat device of kind 'agent' whose person is "agent:<id>", with an MLS basic credential that says it is
// an AI agent and names its owner, so every member's app sees what it is; and for each add, a one-time key package the
// owner's device adds with a Commit and a Welcome like any other (chat_delivery.go). From then on it is one of the
// chat's people, a member, and its being added or removed is a membership event every member reads as a line.
//
//   - Its private keys (the signature key, and each key package's init and encryption keys) are made here and kept
//     only sealed with internal/envelope under LENS_PROVIDER_SECRET_KEK, bound to the workspace and the device. They
//     are opened only by OpenChatAgentKeys, for a chat the agent is a live member of, handed to the agent service's
//     function and wiped after. ChatAgentKeys never prints or logs a key. No route hands them out, and nothing here
//     sends them to the company that runs the agent's AI.
//   - It reads only the chats it is a live member of: once removed it reads nothing of that chat.
//   - Its owner or an admin removes it with a Commit; it takes effect from the next epoch, as for anyone.
//   - Its key can add or remove no one (ErrChatAgentKey); it can never be made an admin, nor made one when the last
//     admin leaves.
//   - A money instruction it acts on from a chat must be its owner's message (ChatAgentMoneyInstruction): from anyone
//     else in the chat it is refused, as today only the owner instructs an agent and only the owner's signed approval
//     moves money past its rules.
//
// Logs count; they never carry a key, a group or who wrote what.

const (
	// chatAgentPerson prefixes an agent's id as a chat's person, as agent_postings name an agent's account.
	chatAgentPerson = "agent:"
	// ChatAgentLabel is what an agent's credential and its row in a chat's people say it is.
	ChatAgentLabel = "AI agent"
	// chatAgentKeyPackageLife is how long a key package made for an add stays good for its Commit.
	chatAgentKeyPackageLife = 7 * 24 * time.Hour
)

var (
	// ErrChatAgentNotOwner is someone other than an agent's owner adding it to a chat, or instructing it to move money.
	ErrChatAgentNotOwner = errors.New("economy: only the agent's owner can add it to a chat or tell it to move money")
	// ErrChatAgentKey is an agent's own device committing an add or a remove.
	ErrChatAgentKey = errors.New("economy: an agent's key cannot add or remove anyone in a chat")
	// ErrChatAgentNoChats is adding to a chat an agent connected by a code that did not ask to read chats (B68.60).
	ErrChatAgentNoChats = errors.New("economy: this agent did not ask to read chats when it was connected, so it cannot be added to one")
	// ErrChatAgentNoCustody: an agent's chat keys are sealed under LENS_PROVIDER_SECRET_KEK, and it is not set.
	ErrChatAgentNoCustody = errors.New("economy: agents cannot join encrypted chats here yet: LENS_PROVIDER_SECRET_KEK is not set")
	// ErrChatAgentInChat is an agent added to a chat it is in.
	ErrChatAgentInChat = errors.New("economy: the agent is in this chat already")
)

// SetChatAgentKeyring gives the store the keyring agents' chat keys are sealed under; without one, no agent joins a chat.
func (s *DualTokenStore) SetChatAgentKeyring(ring *envelope.Keyring) { s.chatAgentRing = ring }

func isChatAgent(person string) bool { return strings.HasPrefix(person, chatAgentPerson) }

// chatAgentOwner is the owner of the agent whose chat person is person, inside q: "" when it has none or is archived.
func chatAgentOwner(ctx context.Context, q pgx.Tx, person string) (string, error) {
	var owner string
	err := q.QueryRow(ctx, `SELECT owner_user_id FROM agent_accounts WHERE id = $1 AND kind = 'agent' AND archived_at IS NULL`,
		strings.TrimPrefix(person, chatAgentPerson)).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("economy: chat agents: %w", err)
	}
	return owner, nil
}

// ChatGroupAgent is an agent among a chat's people: its label is always "AI agent", and it names its owner.
type ChatGroupAgent struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Label     string  `json:"label"`
	Owner     *string `json:"owner"`      // the owner's chat profile's id
	OwnerName string  `json:"owner_name"` // the name the owner shows in chat
	// WhoMayAsk is who may ask it in this chat (B68.102): everyone, owner or pending. Only where a chat's agents are read.
	WhoMayAsk string `json:"who_may_ask,omitempty"`
}

// chatAgentCredentialIdentity is what an agent's credential names: that it is an AI agent, which, and whose.
type chatAgentCredentialIdentity struct {
	Label     string `json:"label"`
	Agent     string `json:"agent"`
	Name      string `json:"name"`
	Owner     string `json:"owner"`
	OwnerName string `json:"owner_name"`
}

// ChatAgentAdd is what the owner's device needs to add its agent with a Commit: the agent's device, its credential
// and a key package claimed for this add, each base64url.
type ChatAgentAdd struct {
	DeviceID     string         `json:"device_id"`
	Credential   string         `json:"credential"`
	SignatureKey string         `json:"signature_key"` // B68.85: the device's public key, for the owner's phone to trust
	KeyPackage   string         `json:"key_package"`
	Agent        ChatGroupAgent `json:"agent"`
}

func chatAgentSignatureAAD(workspaceID, deviceID string) []byte {
	return []byte(workspaceID + "|chat_agent_signature_key|" + deviceID)
}

func chatAgentKeyPackageAAD(workspaceID, deviceID string, keyPackageID int64) []byte {
	return []byte(fmt.Sprintf("%s|chat_agent_key_package|%s|%d", workspaceID, deviceID, keyPackageID))
}

func (s *DualTokenStore) sealChatAgentKey(plain, aad []byte) (string, error) {
	sealed, err := s.chatAgentRing.Seal(plain, aad)
	if err != nil {
		return "", fmt.Errorf("economy: chat agents: %w", err)
	}
	raw, err := json.Marshal(sealed)
	return string(raw), err
}

// AddChatAgent makes ready agentID, of workspaceID, to be added to groupID by its owner userID's device deviceID, a
// live member of it: the agent's chat device (made the first time, its signature key sealed) and a fresh key package,
// claimed by the owner, whose private halves are sealed. The owner's device then commits the Add with its Welcome.
// B68.102: it joins pending, unless its owner is an admin of the chat and picks whoMayAsk (everyone or owner) here;
// whoMayAsk from an owner who is not an admin is ErrChatNotAdmin.
func (s *DualTokenStore) AddChatAgent(ctx context.Context, workspaceID, userID, deviceID string, groupID []byte, agentID, whoMayAsk string) (ChatAgentAdd, error) {
	if s.chatAgentRing == nil {
		return ChatAgentAdd{}, ErrChatAgentNoCustody
	}
	if whoMayAsk != "" && !validChatAgentAsk(whoMayAsk) {
		return ChatAgentAdd{}, fmt.Errorf("%w: who may ask an agent is everyone, owner or pending", ErrChatDeliveryInvalid)
	}
	tx, _, lastSeq, _, err := s.liveChatGroupMember(ctx, userID, deviceID, groupID, true)
	if err != nil {
		return ChatAgentAdd{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var name, owner string
	err = tx.QueryRow(ctx, `SELECT name, owner_user_id FROM agent_accounts
		WHERE id = $1 AND workspace_id = $2 AND kind = 'agent' AND archived_at IS NULL FOR UPDATE`, agentID, workspaceID).Scan(&name, &owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return ChatAgentAdd{}, ErrAgentNotFound
	}
	if err != nil {
		return ChatAgentAdd{}, fmt.Errorf("economy: chat agents: %w", err)
	}
	if owner == "" || owner != userID {
		return ChatAgentAdd{}, ErrChatAgentNotOwner
	}
	if err := agentReadsChats(ctx, tx, agentID); err != nil {
		return ChatAgentAdd{}, err
	}
	out := ChatAgentAdd{Agent: ChatGroupAgent{ID: agentID, Name: name, Label: ChatAgentLabel}}
	if err := tx.QueryRow(ctx, `SELECT id, name FROM chat_profiles WHERE user_id = $1`, userID).Scan(&out.Agent.Owner, &out.Agent.OwnerName); err != nil &&
		!errors.Is(err, pgx.ErrNoRows) {
		return ChatAgentAdd{}, fmt.Errorf("economy: chat agents: %w", err)
	}
	var in bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat_group_members m JOIN chat_devices d ON d.id = m.device_id
		WHERE m.group_id = $1 AND m.left_epoch IS NULL AND d.user_id = $2)`, groupID, chatAgentPerson+agentID).Scan(&in); err != nil {
		return ChatAgentAdd{}, fmt.Errorf("economy: chat agents: %w", err)
	}
	if in {
		return ChatAgentAdd{}, ErrChatAgentInChat
	}
	// B68.102: an agent added (again) starts pending; an admin who owns it approves it in this same step.
	if _, err := tx.Exec(ctx, `DELETE FROM chat_group_agent_askers WHERE group_id = $1 AND agent_id = $2`, groupID, agentID); err != nil {
		return ChatAgentAdd{}, fmt.Errorf("economy: chat agents: %w", err)
	}
	out.Agent.WhoMayAsk = ChatAgentAskPending
	if whoMayAsk != "" && whoMayAsk != ChatAgentAskPending {
		if mine, err := chatGroupRole(ctx, tx, groupID, userID); err != nil {
			return ChatAgentAdd{}, err
		} else if mine != chatRoleAdmin {
			return ChatAgentAdd{}, ErrChatNotAdmin
		}
		if err := setChatGroupAgentAsk(ctx, tx, groupID, workspaceID, agentID, whoMayAsk, userID, lastSeq); err != nil {
			return ChatAgentAdd{}, err
		}
		out.Agent.WhoMayAsk = whoMayAsk
	}

	want, err := chatAgentCredential(out.Agent)
	if err != nil {
		return ChatAgentAdd{}, err
	}
	var credential []byte
	var sealedSig []byte
	err = tx.QueryRow(ctx, `SELECT a.device_id, d.credential, a.signature_key_sealed FROM chat_agent_devices a
		JOIN chat_devices d ON d.id = a.device_id WHERE a.agent_id = $1 AND a.workspace_id = $2 AND d.revoked_at IS NULL`,
		agentID, workspaceID).Scan(&out.DeviceID, &credential, &sealedSig)
	if err == nil && !bytes.Equal(credential, want) {
		// Renamed, or another owner since: the old device's credential names them wrongly, so it goes with its keys
		// and a new one is made. Chats it is still in show it until it is removed.
		if _, err := tx.Exec(ctx, `UPDATE chat_devices SET revoked_at = now() WHERE id = $1`, out.DeviceID); err != nil {
			return ChatAgentAdd{}, fmt.Errorf("economy: chat agents: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM chat_agent_devices WHERE device_id = $1`, out.DeviceID); err != nil {
			return ChatAgentAdd{}, fmt.Errorf("economy: chat agents: %w", err)
		}
		err = pgx.ErrNoRows
	}
	var sig ed25519.PrivateKey
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		sig, credential, err = s.newChatAgentDevice(ctx, tx, workspaceID, deviceID, &out, want)
		if err != nil {
			return ChatAgentAdd{}, err
		}
	case err != nil:
		return ChatAgentAdd{}, fmt.Errorf("economy: chat agents: %w", err)
	default:
		var sealed envelope.Sealed
		if err := json.Unmarshal(sealedSig, &sealed); err != nil {
			return ChatAgentAdd{}, fmt.Errorf("economy: chat agents: %w", err)
		}
		if err := s.chatAgentRing.Use(sealed, chatAgentSignatureAAD(workspaceID, out.DeviceID), func(pt []byte) error {
			sig = append(ed25519.PrivateKey(nil), pt...)
			return nil
		}); err != nil {
			return ChatAgentAdd{}, fmt.Errorf("economy: chat agents: an agent's chat key cannot be opened: %w", err)
		}
	}
	defer wipeBytes(sig)
	out.SignatureKey = b64url.EncodeToString(sig.Public().(ed25519.PublicKey))

	kp, err := mlskeys.NewAgentKeyPackage(sig, credential, time.Now().Add(chatAgentKeyPackageLife))
	if err != nil {
		return ChatAgentAdd{}, fmt.Errorf("economy: chat agents: %w", err)
	}
	private := append(append([]byte(nil), kp.InitKey...), kp.EncryptionKey...)
	defer wipeBytes(private)
	defer wipeBytes(kp.InitKey)
	defer wipeBytes(kp.EncryptionKey)
	var kpID int64
	if err := tx.QueryRow(ctx, `INSERT INTO chat_key_packages (device_id, workspace_id, key_package, not_after, claimed_at, claimed_by)
		VALUES ($1, $2, $3, $4, now(), $5) RETURNING id`, out.DeviceID, workspaceID, kp.KeyPackage, time.Now().Add(chatAgentKeyPackageLife), userID).Scan(&kpID); err != nil {
		return ChatAgentAdd{}, fmt.Errorf("economy: chat agents: %w", err)
	}
	sealedKP, err := s.sealChatAgentKey(private, chatAgentKeyPackageAAD(workspaceID, out.DeviceID, kpID))
	if err != nil {
		return ChatAgentAdd{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO chat_agent_key_packages (key_package_id, device_id, workspace_id, private_sealed) VALUES ($1, $2, $3, $4::jsonb)`,
		kpID, out.DeviceID, workspaceID, sealedKP); err != nil {
		return ChatAgentAdd{}, fmt.Errorf("economy: chat agents: %w", err)
	}
	// B68.80: framed as an MLSMessage, as a device's add_members reads a key package; kept bare, as its Welcome names it.
	out.Credential, out.KeyPackage = b64url.EncodeToString(credential), b64url.EncodeToString(mlskeys.KeyPackageMessage(kp.KeyPackage))
	if err := tx.Commit(ctx); err != nil {
		return ChatAgentAdd{}, err
	}
	slog.Info("chat agents: key package made for an add", "key_packages", 1)
	return out, nil
}

// chatAgentCredential is the credential agent's chat device holds: its label, its id and name, and its owner's.
func chatAgentCredential(agent ChatGroupAgent) ([]byte, error) {
	owner := ""
	if agent.Owner != nil {
		owner = *agent.Owner
	}
	identity, err := json.Marshal(chatAgentCredentialIdentity{Label: ChatAgentLabel, Agent: agent.ID, Name: agent.Name,
		Owner: owner, OwnerName: agent.OwnerName})
	if err != nil {
		return nil, err
	}
	credential := mlskeys.BasicCredential(identity)
	if len(credential) > chatCredentialMaxBytes {
		return nil, fmt.Errorf("%w: the agent's name is too long for its chat credential", ErrChatDeliveryInvalid)
	}
	return credential, nil
}

// newChatAgentDevice makes out.Agent's chat device inside tx, approved by its owner's device ownerDevice: a new
// signature key, kept sealed, and its credential. It answers the signature key and the credential.
func (s *DualTokenStore) newChatAgentDevice(ctx context.Context, tx pgx.Tx, workspaceID, ownerDevice string, out *ChatAgentAdd, credential []byte) (ed25519.PrivateKey, []byte, error) {
	pub, sig, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("economy: chat agents: %w", err)
	}
	if out.DeviceID, err = randomID("cdev_"); err != nil {
		return nil, nil, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO chat_devices (id, user_id, workspace_id, name, kind, ciphersuite, signature_key, credential,
		approved_with, approved_by_device) VALUES ($1, $2, $3, $4, 'agent', $5, $6, $7, 'chat_device', $8)`,
		out.DeviceID, chatAgentPerson+out.Agent.ID, workspaceID, out.Agent.Name, mlskeys.SuiteX25519AES128, []byte(pub), credential, ownerDevice); err != nil {
		return nil, nil, fmt.Errorf("economy: chat agents: %w", err)
	}
	sealed, err := s.sealChatAgentKey(sig, chatAgentSignatureAAD(workspaceID, out.DeviceID))
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO chat_agent_devices (device_id, workspace_id, agent_id, signature_key_sealed) VALUES ($1, $2, $3, $4::jsonb)`,
		out.DeviceID, workspaceID, out.Agent.ID, sealed); err != nil {
		return nil, nil, fmt.Errorf("economy: chat agents: %w", err)
	}
	return sig, credential, nil
}

func wipeBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// chatAgentDevice is agentID's live chat device in workspaceID; ErrChatNotMember when it has none, so an agent that
// never joined a chat reads as one that is not in this one.
func (s *DualTokenStore) chatAgentDevice(ctx context.Context, workspaceID, agentID string) (string, error) {
	var device string
	err := s.pool.QueryRow(ctx, `SELECT a.device_id FROM chat_agent_devices a JOIN chat_devices d ON d.id = a.device_id
		WHERE a.agent_id = $1 AND a.workspace_id = $2 AND d.revoked_at IS NULL`, agentID, workspaceID).Scan(&device)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrChatNotMember
	}
	if err != nil {
		return "", fmt.Errorf("economy: chat agents: %w", err)
	}
	return device, nil
}

// chatAgentInGroup is agentID's device, a live member of groupID: ErrChatNotMember otherwise. A device whose credential
// names someone other than the agent's owner now, or an archived agent's, is ErrChatAgentNotOwner: the agent stays
// silent there until its owner adds it again.
func (s *DualTokenStore) chatAgentInGroup(ctx context.Context, workspaceID, agentID string, groupID []byte) (string, error) {
	device, err := s.chatAgentDevice(ctx, workspaceID, agentID)
	if err != nil {
		return "", err
	}
	var in bool
	var credential []byte
	var owner *string
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat_group_members WHERE group_id = $1 AND device_id = $2 AND left_epoch IS NULL),
		(SELECT credential FROM chat_devices WHERE id = $2),
		(SELECT p.id FROM agent_accounts a JOIN chat_profiles p ON p.user_id = a.owner_user_id
		 WHERE a.id = $3 AND a.workspace_id = $4 AND a.kind = 'agent' AND a.archived_at IS NULL AND a.owner_user_id <> '')`,
		groupID, device, agentID, workspaceID).Scan(&in, &credential, &owner); err != nil {
		return "", fmt.Errorf("economy: chat agents: %w", err)
	}
	if !in {
		return "", ErrChatNotMember
	}
	var named chatAgentCredentialIdentity
	if identity, err := mlskeys.CredentialIdentity(credential); err == nil {
		_ = json.Unmarshal(identity, &named)
	}
	if owner == nil || named.Owner != *owner {
		return "", ErrChatAgentNotOwner
	}
	return device, nil
}

// ChatAgentGroups are the ids of the chats agentID of workspaceID is a live member of: the only ones it reads.
func (s *DualTokenStore) ChatAgentGroups(ctx context.Context, workspaceID, agentID string) ([][]byte, error) {
	device, err := s.chatAgentDevice(ctx, workspaceID, agentID)
	if errors.Is(err, ErrChatNotMember) {
		return [][]byte{}, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT group_id FROM chat_group_members WHERE device_id = $1 AND left_epoch IS NULL ORDER BY joined_seq, group_id`, device)
	if err != nil {
		return nil, fmt.Errorf("economy: chat agents: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[[]byte])
}

// ChatAgentMessage is one of a chat's messages as the agent service reads it: FromOwner says Lens knows the agent's
// owner sent it, from one of their own devices.
type ChatAgentMessage struct {
	ChatMessage
	FromOwner bool `json:"from_owner"`
}

// ChatAgentPage is a page of a chat's messages for the agent service.
type ChatAgentPage struct {
	Epoch    int64              `json:"epoch"`
	Messages []ChatAgentMessage `json:"messages"`
	More     bool               `json:"more"`
}

// FetchChatAgentMessages hands the agent service up to limit of groupID's messages after after, for agentID of
// workspaceID, a live member of it (ErrChatNotMember otherwise), each marked whether its owner sent it.
func (s *DualTokenStore) FetchChatAgentMessages(ctx context.Context, workspaceID, agentID string, groupID []byte, after int64, limit int) (ChatAgentPage, error) {
	device, err := s.chatAgentInGroup(ctx, workspaceID, agentID, groupID)
	if err != nil {
		return ChatAgentPage{}, err
	}
	var page ChatMessagePage
	err = s.asChatAgentDevice(ctx, workspaceID, agentID, device, func(ctx context.Context) error {
		page, err = s.FetchChatMessages(ctx, chatAgentPerson+agentID, device, groupID, after, limit)
		return err
	})
	if err != nil {
		return ChatAgentPage{}, err
	}
	out := ChatAgentPage{Epoch: page.Epoch, More: page.More, Messages: make([]ChatAgentMessage, 0, len(page.Messages))}
	seqs := make([]int64, 0, len(page.Messages))
	for _, m := range page.Messages {
		seqs = append(seqs, m.Seq)
	}
	rows, err := s.pool.Query(ctx, `SELECT m.seq FROM chat_messages m JOIN chat_devices d ON d.id = m.sender_device
		JOIN agent_accounts a ON a.id = $3 AND a.owner_user_id <> '' AND a.owner_user_id = d.user_id
		WHERE m.group_id = $1 AND m.seq = ANY($2)`, groupID, seqs, agentID)
	if err != nil {
		return ChatAgentPage{}, fmt.Errorf("economy: chat agents: %w", err)
	}
	owners, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return ChatAgentPage{}, fmt.Errorf("economy: chat agents: %w", err)
	}
	fromOwner := map[int64]bool{}
	for _, seq := range owners {
		fromOwner[seq] = true
	}
	for _, m := range page.Messages {
		out.Messages = append(out.Messages, ChatAgentMessage{ChatMessage: m, FromOwner: fromOwner[m.Seq]})
	}
	return out, nil
}

// FetchChatAgentWelcomes hands the agent service the Welcomes waiting for agentID's device after the id after.
func (s *DualTokenStore) FetchChatAgentWelcomes(ctx context.Context, workspaceID, agentID string, after int64) ([]ChatWelcome, error) {
	device, err := s.chatAgentDevice(ctx, workspaceID, agentID)
	if errors.Is(err, ErrChatNotMember) {
		return []ChatWelcome{}, nil
	}
	if err != nil {
		return nil, err
	}
	var out []ChatWelcome
	err = s.asChatAgentDevice(ctx, workspaceID, agentID, device, func(ctx context.Context) error {
		out, err = s.FetchChatWelcomes(ctx, chatAgentPerson+agentID, device, after)
		return err
	})
	return out, err
}

// PostChatAgentMessage stores message, an MLSMessage the agent service made for agentID in groupID, a chat it is a live
// member of. A Commit from it that adds or removes anyone is ErrChatAgentKey (applyChatCommit).
func (s *DualTokenStore) PostChatAgentMessage(ctx context.Context, workspaceID, agentID string, groupID, message []byte) (ChatPosted, error) {
	device, err := s.chatAgentInGroup(ctx, workspaceID, agentID, groupID)
	if err != nil {
		return ChatPosted{}, err
	}
	var out ChatPosted
	err = s.asChatAgentDevice(ctx, workspaceID, agentID, device, func(ctx context.Context) error {
		out, err = s.PostChatMessage(ctx, chatAgentPerson+agentID, device, groupID, message, nil, nil)
		return err
	})
	return out, err
}

// openChatAgentKey opens raw, a key of an agent's sealed under aad, into a copy the caller wipes.
func (s *DualTokenStore) openChatAgentKey(raw, aad []byte) ([]byte, error) {
	var sealed envelope.Sealed
	if err := json.Unmarshal(raw, &sealed); err != nil {
		return nil, fmt.Errorf("economy: chat agents: %w", err)
	}
	var out []byte
	if err := s.chatAgentRing.Use(sealed, aad, func(pt []byte) error { out = append([]byte(nil), pt...); return nil }); err != nil {
		return nil, fmt.Errorf("economy: chat agents: an agent's chat key cannot be opened: %w", err)
	}
	return out, nil
}

// asChatAgentDevice runs fn as agentID's device of workspaceID, proven as any device is (B50.73): it takes a challenge,
// signs it with the agent's own signature key, opened from its seal and wiped straight after, and opens a session whose
// token only fn's context carries. The session ends when fn returns, so its token answers nothing after the call.
func (s *DualTokenStore) asChatAgentDevice(ctx context.Context, workspaceID, agentID, device string, fn func(context.Context) error) error {
	if s.chatAgentRing == nil {
		return ErrChatAgentNoCustody
	}
	var rawSig []byte
	if err := s.pool.QueryRow(ctx, `SELECT signature_key_sealed FROM chat_agent_devices WHERE device_id = $1`, device).Scan(&rawSig); err != nil {
		return fmt.Errorf("economy: chat agents: %w", err)
	}
	person := chatAgentPerson + agentID
	challenge, err := s.ChatDeviceSessionChallenge(ctx, workspaceID, person, device)
	if err != nil {
		return err
	}
	sig, err := s.openChatAgentKey(rawSig, chatAgentSignatureAAD(workspaceID, device))
	if err != nil {
		return err
	}
	if len(sig) != ed25519.PrivateKeySize {
		wipeBytes(sig)
		return errors.New("economy: chat agents: the agent's signature key is not an Ed25519 key")
	}
	signature := ed25519.Sign(ed25519.PrivateKey(sig), ChatDeviceSessionMessage(challenge, device))
	wipeBytes(sig)
	session, err := s.OpenChatDeviceSession(ctx, workspaceID, person, device, challenge, signature)
	if err != nil {
		return err
	}
	defer func() {
		sum := sha256.Sum256([]byte(session.Token))
		if _, err := s.pool.Exec(context.WithoutCancel(ctx), `DELETE FROM chat_device_sessions WHERE token_hash = $1`, sum[:]); err != nil {
			slog.Warn("chat agents: an agent device's session could not be ended; it lapses on its own", "err", err)
		}
	}()
	return fn(WithChatDeviceToken(ctx, session.Token))
}

// ChatAgentKeyPackage is one key package's private halves.
type ChatAgentKeyPackage struct {
	ID            int64  // its chat_key_packages row (B68.76)
	KeyPackage    []byte // the key package, as serialised (B68.76: the agent service joins with it)
	Ref           []byte // its KeyPackageRef, as a Welcome names it
	InitKey       []byte
	EncryptionKey []byte
}

// ChatAgentKeys are an agent's private chat keys, open only inside OpenChatAgentKeys's function. They never print.
type ChatAgentKeys struct {
	SignatureKey ed25519.PrivateKey
	KeyPackages  []ChatAgentKeyPackage
}

func (ChatAgentKeys) String() string       { return "ChatAgentKeys{sealed}" }
func (k ChatAgentKeys) GoString() string   { return k.String() }
func (ChatAgentKeys) LogValue() slog.Value { return slog.StringValue("sealed") }
func (k ChatAgentKeys) MarshalJSON() ([]byte, error) {
	return nil, errors.New("economy: an agent's chat keys are never serialised")
}

func (k ChatAgentKeys) wipe() {
	wipeBytes(k.SignatureKey)
	for _, p := range k.KeyPackages {
		wipeBytes(p.InitKey)
		wipeBytes(p.EncryptionKey)
	}
}

// OpenChatAgentKeys opens agentID's chat keys for the agent service to read or answer groupID, a chat the agent is a
// live member of (ErrChatNotMember otherwise, fn never called), hands them to fn and wipes them when fn returns.
func (s *DualTokenStore) OpenChatAgentKeys(ctx context.Context, workspaceID, agentID string, groupID []byte, fn func(ChatAgentKeys) error) error {
	if s.chatAgentRing == nil {
		return ErrChatAgentNoCustody
	}
	device, err := s.chatAgentInGroup(ctx, workspaceID, agentID, groupID)
	if err != nil {
		return err
	}
	var keys ChatAgentKeys
	defer keys.wipe()
	var rawSig []byte
	if err := s.pool.QueryRow(ctx, `SELECT signature_key_sealed FROM chat_agent_devices WHERE device_id = $1`, device).Scan(&rawSig); err != nil {
		return fmt.Errorf("economy: chat agents: %w", err)
	}
	open := s.openChatAgentKey
	sig, err := open(rawSig, chatAgentSignatureAAD(workspaceID, device))
	if err != nil {
		return err
	}
	keys.SignatureKey = sig
	rows, err := s.pool.Query(ctx, `SELECT a.key_package_id, p.key_package, a.private_sealed FROM chat_agent_key_packages a
		JOIN chat_key_packages p ON p.id = a.key_package_id WHERE a.device_id = $1 ORDER BY a.key_package_id`, device)
	if err != nil {
		return fmt.Errorf("economy: chat agents: %w", err)
	}
	type sealedKP struct {
		id      int64
		kp, raw []byte
	}
	sealed, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (sealedKP, error) {
		var k sealedKP
		return k, row.Scan(&k.id, &k.kp, &k.raw)
	})
	if err != nil {
		return fmt.Errorf("economy: chat agents: %w", err)
	}
	for _, k := range sealed {
		private, err := open(k.raw, chatAgentKeyPackageAAD(workspaceID, device, k.id))
		if err != nil {
			return err
		}
		if len(private) != 64 {
			wipeBytes(private)
			return fmt.Errorf("economy: chat agents: key package %d's private keys are not two X25519 keys", k.id)
		}
		keys.KeyPackages = append(keys.KeyPackages, ChatAgentKeyPackage{ID: k.id, KeyPackage: k.kp, Ref: mlskeys.KeyPackageRef(k.kp),
			InitKey: private[:32], EncryptionKey: private[32:]})
	}
	slog.Info("chat agents: keys opened for the agent service", "key_packages", len(keys.KeyPackages))
	return fn(keys)
}

// ChatAgentMoneyInstruction answers whether the agent service may act, for agentID, on the money instruction in
// message seq of groupID: only when its owner sent it (ErrChatAgentNotOwner otherwise), in a chat the agent is a live
// member of (ErrChatNotMember otherwise). Anything it then pays still goes through its rules and its owner's signed
// approval, unchanged.
func (s *DualTokenStore) ChatAgentMoneyInstruction(ctx context.Context, workspaceID, agentID string, groupID []byte, seq int64) error {
	if _, err := s.chatAgentInGroup(ctx, workspaceID, agentID, groupID); err != nil {
		return err
	}
	var sender, owner *string
	var kind string
	err := s.pool.QueryRow(ctx, `SELECT d.user_id, m.kind, a.owner_user_id FROM chat_messages m
		LEFT JOIN chat_devices d ON d.id = m.sender_device
		JOIN agent_accounts a ON a.id = $3 AND a.workspace_id = $4 AND a.archived_at IS NULL
		WHERE m.group_id = $1 AND m.seq = $2`, groupID, seq, agentID, workspaceID).Scan(&sender, &kind, &owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: no such message in this chat", ErrChatDeliveryInvalid)
	}
	if err != nil {
		return fmt.Errorf("economy: chat agents: %w", err)
	}
	if kind != "application" || sender == nil || owner == nil || *owner == "" || *sender != *owner {
		slog.Info("chat agents: a money instruction not from the agent's owner refused")
		return ErrChatAgentNotOwner
	}
	return nil
}
