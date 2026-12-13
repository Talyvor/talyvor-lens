package economy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// chat_group_invites.go — B68.38: INVITE LINKS FOR ENCRYPTED GROUPS (Talyvor Chat Phase 3, on chat_groups.go).
//
// An admin's device makes a link for its chat: a 32-character token from crypto/rand, of which Lens keeps only the
// SHA-256, an expiry of at most ChatInviteMaxDays days, and a number of uses — one by default, at most the chat's free
// places. An admin switches a link off at once, and a link dies with its inviter's admin role.
//
// Opening a link shows only the chat's member count and the inviter's name, never its people. A person who uses it —
// one with a handle and an identity check that stands, so someone new signs up and is checked first — asks to join,
// which takes one use. An admin's device then claims their key packages and adds their devices with a Commit
// (chatJoinAsked opens both to it); Lens never adds anyone itself, since it can't. A person either of whom blocked the
// inviter (B68.23) finds the inviter's links as if they did not exist. Logs count only.

const (
	// ChatInviteMaxDays is the longest a link lasts, and how long one lasts when its admin names no expiry.
	ChatInviteMaxDays = 30
	// chatInviteTokenBytes is a token's randomness: 24 bytes, 32 characters base64url.
	chatInviteTokenBytes = 24
)

var (
	// ErrChatInviteNotFound is a link that is not live: never made, expired, used up, switched off, or of someone who
	// blocked the caller or whom they blocked.
	ErrChatInviteNotFound = errors.New("economy: that invite link doesn't work any more: ask for a new one")
	// ErrChatInviteInGroup is a person already in the chat using its link.
	ErrChatInviteInGroup = errors.New("economy: you're already in this chat")
	// ErrChatJoinRequestNotFound is no ask to join waiting with that id in the chat.
	ErrChatJoinRequestNotFound = errors.New("economy: no ask to join with that id is waiting in this chat")
)

// ChatGroupInvite is a link as its admins see it. Token is shown once, when it is made.
type ChatGroupInvite struct {
	ID        int64     `json:"id"`
	Token     string    `json:"token,omitempty"`
	Uses      int       `json:"uses"`
	Used      int       `json:"used"`
	ExpiresAt time.Time `json:"expires_at"`
	By        *string   `json:"by"` // the chat profile's id of the admin who made it
}

// ChatInvitePreview is all a link shows before someone asks to join: how many people the chat has and who invited them.
type ChatInvitePreview struct {
	Members int    `json:"members"`
	Inviter string `json:"inviter"`
}

// ChatJoinRequest is an ask to join a chat, as its admins see it.
type ChatJoinRequest struct {
	ID     int64      `json:"id"`
	Person ChatPerson `json:"person"`
	At     time.Time  `json:"at"`
}

func chatInviteDigest(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// chatGroupAdmin opens a transaction on groupID, its row locked, for userID's device deviceID, an admin's live member
// device of it: ErrChatNotMember or ErrChatNotAdmin otherwise.
func (s *DualTokenStore) chatGroupAdmin(ctx context.Context, userID, deviceID string, groupID []byte) (pgx.Tx, error) {
	tx, _, _, _, err := s.liveChatGroupMember(ctx, userID, deviceID, groupID, true)
	if err != nil {
		return nil, err
	}
	role, err := chatGroupRole(ctx, tx, groupID, userID)
	if err == nil && role != chatRoleAdmin {
		err = ErrChatNotAdmin
	}
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

// CreateChatGroupInvite makes a link to groupID lasting days days (ChatInviteMaxDays when 0) for uses people (one when
// 0), as userID's device deviceID, an admin's live member device.
func (s *DualTokenStore) CreateChatGroupInvite(ctx context.Context, userID, deviceID string, groupID []byte, days, uses int) (ChatGroupInvite, error) {
	if days == 0 {
		days = ChatInviteMaxDays
	}
	if uses == 0 {
		uses = 1
	}
	if days < 1 || days > ChatInviteMaxDays || uses < 1 {
		return ChatGroupInvite{}, fmt.Errorf("%w: a link lasts 1 to %d days and is used at least once", ErrChatDeliveryInvalid, ChatInviteMaxDays)
	}
	tx, err := s.chatGroupAdmin(ctx, userID, deviceID, groupID)
	if err != nil {
		return ChatGroupInvite{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if room, err := roomChatStanding(ctx, tx, groupID, userID); err != nil {
		return ChatGroupInvite{}, err
	} else if room.linked {
		return ChatGroupInvite{}, ErrChatRoomLinks // B68.40
	}
	var people int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM chat_group_roles WHERE group_id = $1`, groupID).Scan(&people); err != nil {
		return ChatGroupInvite{}, fmt.Errorf("economy: chat invites: %w", err)
	}
	free := ChatGroupMaxPeople - people
	if free < 1 {
		return ChatGroupInvite{}, ErrChatGroupFull
	}
	if uses > free {
		return ChatGroupInvite{}, fmt.Errorf("%w: a link is used at most by as many people as the chat has places for (%d)", ErrChatDeliveryInvalid, free)
	}
	raw := make([]byte, chatInviteTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return ChatGroupInvite{}, fmt.Errorf("economy: chat invites: %w", err)
	}
	inv := ChatGroupInvite{Token: b64url.EncodeToString(raw), Uses: uses}
	if err := tx.QueryRow(ctx, `INSERT INTO chat_group_invites (group_id, token_sha256, created_by, uses, expires_at)
		VALUES ($1, $2, $3, $4, now() + make_interval(days => $5)) RETURNING id, expires_at`,
		groupID, chatInviteDigest(inv.Token), userID, uses, days).Scan(&inv.ID, &inv.ExpiresAt); err != nil {
		return ChatGroupInvite{}, fmt.Errorf("economy: chat invites: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT id FROM chat_profiles WHERE user_id = $1`, userID).Scan(&inv.By); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ChatGroupInvite{}, fmt.Errorf("economy: chat invites: %w", err)
	}
	return inv, tx.Commit(ctx)
}

// ChatGroupInvites lists groupID's live links, newest first, for userID's device deviceID, an admin's live member device.
func (s *DualTokenStore) ChatGroupInvites(ctx context.Context, userID, deviceID string, groupID []byte) ([]ChatGroupInvite, error) {
	tx, err := s.chatGroupAdmin(ctx, userID, deviceID, groupID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT i.id, i.uses, i.used, i.expires_at, p.id FROM chat_group_invites i
		LEFT JOIN chat_profiles p ON p.user_id = i.created_by
		WHERE i.group_id = $1 AND i.switched_off_at IS NULL AND i.expires_at > now() AND i.used < i.uses
		ORDER BY i.id DESC`, groupID)
	if err != nil {
		return nil, fmt.Errorf("economy: chat invites: %w", err)
	}
	defer rows.Close()
	out := []ChatGroupInvite{}
	for rows.Next() {
		var inv ChatGroupInvite
		if err := rows.Scan(&inv.ID, &inv.Uses, &inv.Used, &inv.ExpiresAt, &inv.By); err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// SwitchOffChatGroupInvite switches groupID's link inviteID off at once, as userID's device deviceID, an admin's live
// member device. Asks to join it already took stay for the admins to answer.
func (s *DualTokenStore) SwitchOffChatGroupInvite(ctx context.Context, userID, deviceID string, groupID []byte, inviteID int64) error {
	tx, err := s.chatGroupAdmin(ctx, userID, deviceID, groupID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE chat_group_invites SET switched_off_at = COALESCE(switched_off_at, now()) WHERE id = $1 AND group_id = $2`,
		inviteID, groupID)
	if err != nil {
		return fmt.Errorf("economy: chat invites: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrChatInviteNotFound
	}
	return tx.Commit(ctx)
}

// liveChatInvite reads the link token names inside tx, its row locked, for userID: its id, chat and inviter, or
// ErrChatInviteNotFound when it is not live, its inviter is no longer the chat's admin, or either of them blocked the
// other.
func liveChatInvite(ctx context.Context, tx pgx.Tx, userID, token string) (id int64, groupID []byte, inviter string, err error) {
	err = tx.QueryRow(ctx, `SELECT i.id, i.group_id, i.created_by FROM chat_group_invites i
		JOIN chat_group_roles r ON r.group_id = i.group_id AND r.user_id = i.created_by AND r.role = 'admin'
		WHERE i.token_sha256 = $1 AND i.switched_off_at IS NULL AND i.expires_at > now() AND i.used < i.uses
		FOR UPDATE OF i`, chatInviteDigest(token)).Scan(&id, &groupID, &inviter)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, "", ErrChatInviteNotFound
	}
	if err != nil {
		return 0, nil, "", fmt.Errorf("economy: chat invites: %w", err)
	}
	if blocked, err := chatBlocked(ctx, tx, userID, inviter); err != nil {
		return 0, nil, "", err
	} else if blocked {
		return 0, nil, "", ErrChatInviteNotFound
	}
	return id, groupID, inviter, nil
}

// OpenChatInvite shows userID the chat token's link is for: only its member count and the inviter's name.
func (s *DualTokenStore) OpenChatInvite(ctx context.Context, userID, token string) (ChatInvitePreview, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ChatInvitePreview{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, groupID, inviter, err := liveChatInvite(ctx, tx, userID, token)
	if err != nil {
		return ChatInvitePreview{}, err
	}
	var out ChatInvitePreview
	if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM chat_group_roles WHERE group_id = $1),
		COALESCE((SELECT name FROM chat_profiles WHERE user_id = $2), '')`, groupID, inviter).Scan(&out.Members, &out.Inviter); err != nil {
		return ChatInvitePreview{}, fmt.Errorf("economy: chat invites: %w", err)
	}
	return out, tx.Commit(ctx)
}

// JoinChatByInvite has userID ask to join the chat token's link is for, taking one of its uses; asking again while the
// first ask waits takes none. It needs a handle and an identity check that stands.
func (s *DualTokenStore) JoinChatByInvite(ctx context.Context, userID, token string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	inviteID, groupID, _, err := liveChatInvite(ctx, tx, userID, token)
	if err != nil {
		return err
	}
	var hasProfile bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat_profiles WHERE user_id = $1)`, userID).Scan(&hasProfile); err != nil {
		return fmt.Errorf("economy: chat invites: %w", err)
	}
	if !hasProfile {
		return ErrChatProfileNeeded
	}
	if ok, err := chatIdentityChecked(ctx, tx, userID); err != nil {
		return err
	} else if !ok {
		return ErrChatIdentityNeeded
	}
	if role, err := chatGroupRole(ctx, tx, groupID, userID); err != nil {
		return err
	} else if role != "" {
		return ErrChatInviteInGroup
	}
	tag, err := tx.Exec(ctx, `INSERT INTO chat_group_join_requests (group_id, invite_id, user_id) VALUES ($1, $2, $3)
		ON CONFLICT (group_id, user_id) WHERE status = 'waiting' DO NOTHING`, groupID, inviteID, userID)
	if err != nil {
		return fmt.Errorf("economy: chat invites: %w", err)
	}
	if tag.RowsAffected() == 1 {
		if _, err := tx.Exec(ctx, `UPDATE chat_group_invites SET used = used + 1 WHERE id = $1`, inviteID); err != nil {
			return fmt.Errorf("economy: chat invites: %w", err)
		}
	}
	return tx.Commit(ctx)
}

// ChatJoinRequests lists the asks to join groupID waiting, oldest first, for userID's device deviceID, an admin's live
// member device.
func (s *DualTokenStore) ChatJoinRequests(ctx context.Context, userID, deviceID string, groupID []byte) ([]ChatJoinRequest, error) {
	tx, err := s.chatGroupAdmin(ctx, userID, deviceID, groupID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT j.id, j.created_at FROM chat_group_join_requests j
		WHERE j.group_id = $1 AND j.status = 'waiting' ORDER BY j.id`, groupID)
	if err != nil {
		return nil, fmt.Errorf("economy: chat invites: %w", err)
	}
	out := []ChatJoinRequest{}
	for rows.Next() {
		var j ChatJoinRequest
		if err := rows.Scan(&j.ID, &j.At); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, j)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		people, err := chatPeople(ctx, tx, `SELECT `+chatProfileColumns+` FROM chat_group_join_requests j
			JOIN chat_profiles p ON p.user_id = j.user_id WHERE j.id = $1`, out[i].ID)
		if err != nil {
			return nil, err
		}
		if len(people) == 1 {
			out[i].Person = people[0]
		}
	}
	return out, nil
}

// DeclineChatJoinRequest says no to groupID's waiting ask requestID, as userID's device deviceID, an admin's live member
// device. The use it took stays taken.
func (s *DualTokenStore) DeclineChatJoinRequest(ctx context.Context, userID, deviceID string, groupID []byte, requestID int64) error {
	tx, err := s.chatGroupAdmin(ctx, userID, deviceID, groupID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE chat_group_join_requests SET status = 'declined', answered_at = now()
		WHERE id = $1 AND group_id = $2 AND status = 'waiting'`, requestID, groupID)
	if err != nil {
		return fmt.Errorf("economy: chat invites: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrChatJoinRequestNotFound
	}
	return tx.Commit(ctx)
}

// chatJoinAsked reports whether target waits to join, by a link, a chat caller is an admin of — groupID's alone when it
// is not nil — with no block between them. It opens target's devices and key packages to caller, and their adding.
func chatJoinAsked(ctx context.Context, q pgxDB, caller, target string, groupID []byte) (bool, error) {
	if caller == "" || target == "" {
		return false, nil
	}
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat_group_join_requests j
			JOIN chat_group_roles r ON r.group_id = j.group_id AND r.user_id = $1 AND r.role = 'admin'
			WHERE j.user_id = $2 AND j.status = 'waiting' AND ($3::bytea IS NULL OR j.group_id = $3))
		AND NOT EXISTS (SELECT 1 FROM chat_blocks WHERE (blocker_id = $1 AND blocked_id = $2) OR (blocker_id = $2 AND blocked_id = $1))`,
		caller, target, groupID).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("economy: chat invites: %w", err)
	}
	return ok, nil
}
