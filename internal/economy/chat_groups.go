package economy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

// chat_groups.go — B68.37: ENCRYPTED GROUPS WITH ADMINS, ON THE DELIVERY SERVICE (chat_delivery.go).
//
// A chat's members are devices; its people are the persons those devices are, each with a role in chat_group_roles:
// admin or member. The person who makes a chat is its first admin.
//
//   - Only an admin's device commits adding or removing another person's devices, read from the Commit's public part.
//     A member's Commit that does is ErrChatNotAdmin (403). Anyone adds and removes their own devices, and anyone
//     leaves: their device proposes its own Remove and any member commits it.
//   - Only an admin changes a role; the last admin is never made a member.
//   - When the last admin leaves, the longest-standing person left is made admin.
//   - A chat holds at most ChatGroupMaxPeople people.
//   - Its name and picture are ciphertext the members' app seals: Lens keeps them opaque, and only an admin sets them.
//   - Each add, remove, leave and role change is kept as a membership event, for the apps to draw as a line.
//
// The apps see a person as their chat profile's id (B68.23), never their account. Logs count only.

const (
	// ChatGroupMaxPeople is the most people one chat holds (INFERRED in B68.37: keeps a group fast on a phone).
	ChatGroupMaxPeople = 250
	// ChatGroupNameMaxBytes is the largest sealed name of a chat.
	ChatGroupNameMaxBytes = 1 << 10
	// ChatGroupPictureMaxBytes is the largest sealed picture of a chat.
	ChatGroupPictureMaxBytes = 64 << 10

	chatRoleAdmin  = "admin"
	chatRoleMember = "member"
)

var (
	// ErrChatNotAdmin is a member's device doing what only an admin's may.
	ErrChatNotAdmin = errors.New("economy: only an admin of this chat can add or remove people, or change who is an admin")
	// ErrChatGroupFull is a Commit that would take a chat past ChatGroupMaxPeople.
	ErrChatGroupFull = errors.New("economy: a chat holds at most 250 people")
	// ErrChatLastAdmin is the last admin made a member.
	ErrChatLastAdmin = errors.New("economy: a chat keeps at least one admin: make someone else admin first")
)

// ChatGroupPerson is one of a chat's people as a member device reads them.
type ChatGroupPerson struct {
	Person *string         `json:"person"`           // their chat profile's id; null for someone who has none, and for an agent
	Name   *string         `json:"name,omitempty"`   // B68.85: the name they show in chat, for a member not your contact
	Handle *string         `json:"handle,omitempty"` // B68.85: their chat handle
	Agent  *ChatGroupAgent `json:"agent,omitempty"`  // B68.39: an AI agent, with its owner
	Role   string          `json:"role"`             // admin or member
	You    bool            `json:"you,omitempty"`
	Since  time.Time       `json:"since"`
}

// ChatGroup is a chat as a member device reads it.
type ChatGroup struct {
	Epoch   int64             `json:"epoch"`
	Name    *string           `json:"name"`    // sealed by the members' app, base64url; null until an admin sets it
	Picture *string           `json:"picture"` // the same
	People  []ChatGroupPerson `json:"people"`
}

// ChatGroupEvent is one membership event: kind added, removed, left, made_admin or made_member; or B68.102's
// agent_ask_everyone, agent_ask_owner or agent_ask_pending, an admin (By) setting who may ask an agent; or B69.10's
// plan_shared, plan_unshared, plan_locked or plan_unlocked, a line about an agent's plan (Plan) in the chat; or B69.12's
// plan_refund, what of a service's refund went back to the person (Subject) who paid for the item.
type ChatGroupEvent struct {
	ID      int64              `json:"id"`
	Seq     int64              `json:"seq"` // the message it came with
	Kind    string             `json:"kind"`
	By      *string            `json:"by"` // the chat profile's id of who did it; null when Lens did
	Subject *string            `json:"person"`
	Agent   *ChatGroupAgent    `json:"agent,omitempty"` // B68.39: the AI agent added, removed or gone, when it is one
	Plan    *ChatGroupPlanLine `json:"plan,omitempty"`  // B69.10: the plan a plan's line is about, and what it says
	At      time.Time          `json:"at"`
}

// chatGroupRole is userID's role in groupID inside tx: "" when they hold none. In a room's group (B68.40) the room
// decides it: its owner's and editors' people are admins, its other people in the group members, and anyone who left
// the room holds none, whatever chat_group_roles still says.
func chatGroupRole(ctx context.Context, tx pgx.Tx, groupID []byte, userID string) (string, error) {
	room, err := roomChatStanding(ctx, tx, groupID, userID)
	if err != nil {
		return "", err
	}
	if room.linked && !room.reads() {
		return "", nil
	}
	var role string
	err = tx.QueryRow(ctx, `SELECT role FROM chat_group_roles WHERE group_id = $1 AND user_id = $2`, groupID, userID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("economy: chat groups: %w", err)
	}
	if room.linked {
		role = chatRoleMember
		if room.admin() && !isChatAgent(userID) {
			role = chatRoleAdmin
		}
	}
	return role, nil
}

func addChatGroupEvent(ctx context.Context, tx pgx.Tx, groupID []byte, seq int64, kind string, actor *string, subject string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO chat_group_events (group_id, seq, kind, actor_id, subject_id) VALUES ($1, $2, $3, $4, $5)`,
		groupID, seq, kind, actor, subject); err != nil {
		return fmt.Errorf("economy: chat groups: %w", err)
	}
	return nil
}

func sortedPeople(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// moveChatGroupPeople follows a Commit stored as seq from userID in groupID's people: before and after are the people
// with a live device in the chat either side of it, and leaving those whose own device asked to go. A person who
// arrives is a member; one who goes takes their role with them; past ChatGroupMaxPeople is ErrChatGroupFull; and a
// chat its last admin left makes its longest-standing person admin.
func moveChatGroupPeople(ctx context.Context, tx pgx.Tx, groupID []byte, seq int64, userID string, before, after, leaving map[string]bool) error {
	actor := &userID
	arrived := false
	for _, p := range sortedPeople(after) {
		if before[p] {
			continue
		}
		// B68.40: in a room's group the room's owner and editors arrive as admins.
		role := chatRoleMember
		if room, err := roomChatStanding(ctx, tx, groupID, p); err != nil {
			return err
		} else if room.linked && room.admin() && !isChatAgent(p) {
			role = chatRoleAdmin
		}
		tag, err := tx.Exec(ctx, `INSERT INTO chat_group_roles (group_id, user_id, role, granted_by) VALUES ($1, $2, $4, $3)
			ON CONFLICT (group_id, user_id) DO NOTHING`, groupID, p, userID, role)
		if err != nil {
			return fmt.Errorf("economy: chat groups: %w", err)
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		arrived = true
		if err := addChatGroupEvent(ctx, tx, groupID, seq, "added", actor, p); err != nil {
			return err
		}
		// B68.38: their ask to join by a link is answered.
		if _, err := tx.Exec(ctx, `UPDATE chat_group_join_requests SET status = 'added', answered_at = now()
			WHERE group_id = $1 AND user_id = $2 AND status = 'waiting'`, groupID, p); err != nil {
			return fmt.Errorf("economy: chat groups: %w", err)
		}
	}
	if arrived {
		var people int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM chat_group_roles WHERE group_id = $1`, groupID).Scan(&people); err != nil {
			return fmt.Errorf("economy: chat groups: %w", err)
		}
		if people > ChatGroupMaxPeople {
			return ErrChatGroupFull
		}
	}
	went := false
	for _, p := range sortedPeople(before) {
		if after[p] {
			continue
		}
		if _, err := tx.Exec(ctx, `DELETE FROM chat_group_roles WHERE group_id = $1 AND user_id = $2`, groupID, p); err != nil {
			return fmt.Errorf("economy: chat groups: %w", err)
		}
		kind := "removed"
		if leaving[p] {
			kind = "left"
		}
		if err := addChatGroupEvent(ctx, tx, groupID, seq, kind, actor, p); err != nil {
			return err
		}
		went = true
	}
	if !went {
		return nil
	}
	// B68.40: a room's group has the room's owner and editors as admins; it promotes no one of its own.
	if room, err := roomChatStanding(ctx, tx, groupID, userID); err != nil {
		return err
	} else if room.linked {
		return nil
	}
	var promoted string
	err := tx.QueryRow(ctx, `UPDATE chat_group_roles SET role = 'admin', granted_by = NULL, granted_at = now()
		WHERE group_id = $1 AND NOT EXISTS (SELECT 1 FROM chat_group_roles WHERE group_id = $1 AND role = 'admin')
		  AND user_id = (SELECT user_id FROM chat_group_roles WHERE group_id = $1 AND user_id NOT LIKE 'agent:%'
		                 ORDER BY joined_at, user_id LIMIT 1)
		RETURNING user_id`, groupID).Scan(&promoted)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("economy: chat groups: %w", err)
	}
	return addChatGroupEvent(ctx, tx, groupID, seq, "made_admin", nil, promoted)
}

// liveChatGroupMember opens a transaction on groupID, its row locked when lock, for userID's device deviceID, a live
// member of it: ErrChatNotMember otherwise. It answers the group's epoch, its last sequence number and the device's
// membership.
func (s *DualTokenStore) liveChatGroupMember(ctx context.Context, userID, deviceID string, groupID []byte, lock bool) (pgx.Tx, int64, int64, chatMember, error) {
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil {
		return nil, 0, 0, chatMember{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, 0, 0, chatMember{}, err
	}
	var row pgx.Row
	if lock {
		row = tx.QueryRow(ctx, `SELECT epoch, last_seq FROM chat_groups WHERE group_id = $1 FOR UPDATE`, groupID)
	} else {
		row = tx.QueryRow(ctx, `SELECT epoch, last_seq FROM chat_groups WHERE group_id = $1`, groupID)
	}
	var epoch, lastSeq int64
	err = row.Scan(&epoch, &lastSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrChatNotMember
	}
	var me chatMember
	if err == nil {
		me, err = chatMembership(ctx, tx, groupID, deviceID)
	}
	if err == nil && me.leftSeq != nil {
		err = ErrChatNotMember
	}
	if err == nil {
		// B68.40: someone who left a room reads nothing more from its group.
		var room roomStanding
		if room, err = roomChatStanding(ctx, tx, groupID, userID); err == nil && room.linked && !room.reads() {
			err = ErrChatNotMember
		}
	}
	if err != nil {
		_ = tx.Rollback(ctx)
		if !errors.Is(err, ErrChatNotMember) {
			err = fmt.Errorf("economy: chat groups: %w", err)
		}
		return nil, 0, 0, chatMember{}, err
	}
	return tx, epoch, lastSeq, me, nil
}

// SetChatGroupRole makes person (their chat profile's id), one of groupID's people, an admin or a member, as userID's
// device deviceID, an admin's live member device.
func (s *DualTokenStore) SetChatGroupRole(ctx context.Context, userID, deviceID string, groupID []byte, person, role string) error {
	if role != chatRoleAdmin && role != chatRoleMember {
		return fmt.Errorf("%w: a role is admin or member", ErrChatDeliveryInvalid)
	}
	tx, _, lastSeq, _, err := s.liveChatGroupMember(ctx, userID, deviceID, groupID, true)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if mine, err := chatGroupRole(ctx, tx, groupID, userID); err != nil {
		return err
	} else if mine != chatRoleAdmin {
		return ErrChatNotAdmin
	}
	if room, err := roomChatStanding(ctx, tx, groupID, userID); err != nil {
		return err
	} else if room.linked {
		return ErrChatRoomRoles
	}
	var target, current string
	err = tx.QueryRow(ctx, `SELECT r.user_id, r.role FROM chat_group_roles r JOIN chat_profiles p ON p.user_id = r.user_id
		WHERE r.group_id = $1 AND p.id = $2`, groupID, person).Scan(&target, &current)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: that person is not in this chat", ErrChatDeliveryInvalid)
	}
	if err != nil {
		return fmt.Errorf("economy: chat groups: %w", err)
	}
	if current == role {
		return tx.Commit(ctx)
	}
	if role == chatRoleMember {
		var admins int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM chat_group_roles WHERE group_id = $1 AND role = 'admin'`, groupID).Scan(&admins); err != nil {
			return fmt.Errorf("economy: chat groups: %w", err)
		}
		if admins <= 1 {
			return ErrChatLastAdmin
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE chat_group_roles SET role = $3, granted_by = $4, granted_at = now() WHERE group_id = $1 AND user_id = $2`,
		groupID, target, role, userID); err != nil {
		return fmt.Errorf("economy: chat groups: %w", err)
	}
	if err := addChatGroupEvent(ctx, tx, groupID, lastSeq, "made_"+role, &userID, target); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SetChatGroupProfile keeps groupID's name and picture, sealed by the members' app, as userID's device deviceID, an
// admin's live member device. An empty one clears it.
func (s *DualTokenStore) SetChatGroupProfile(ctx context.Context, userID, deviceID string, groupID, name, picture []byte) error {
	if len(name) > ChatGroupNameMaxBytes || len(picture) > ChatGroupPictureMaxBytes {
		return fmt.Errorf("%w: a sealed name is at most 1 KB and a sealed picture at most 64 KB", ErrChatDeliveryInvalid)
	}
	tx, _, _, _, err := s.liveChatGroupMember(ctx, userID, deviceID, groupID, true)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if mine, err := chatGroupRole(ctx, tx, groupID, userID); err != nil {
		return err
	} else if mine != chatRoleAdmin {
		return ErrChatNotAdmin
	}
	orNil := func(b []byte) []byte {
		if len(b) == 0 {
			return nil
		}
		return b
	}
	if _, err := tx.Exec(ctx, `UPDATE chat_groups SET name_sealed = $2, picture_sealed = $3 WHERE group_id = $1`,
		groupID, orNil(name), orNil(picture)); err != nil {
		return fmt.Errorf("economy: chat groups: %w", err)
	}
	return tx.Commit(ctx)
}

// ReadChatGroup hands userID's device deviceID, a live member of groupID, the chat: its sealed name and picture and
// its people with their roles.
func (s *DualTokenStore) ReadChatGroup(ctx context.Context, userID, deviceID string, groupID []byte) (ChatGroup, error) {
	tx, epoch, _, _, err := s.liveChatGroupMember(ctx, userID, deviceID, groupID, false)
	if err != nil {
		return ChatGroup{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	g := ChatGroup{Epoch: epoch, People: []ChatGroupPerson{}}
	var name, picture []byte
	if err := tx.QueryRow(ctx, `SELECT name_sealed, picture_sealed FROM chat_groups WHERE group_id = $1`, groupID).Scan(&name, &picture); err != nil {
		return ChatGroup{}, fmt.Errorf("economy: chat groups: %w", err)
	}
	if name != nil {
		n := b64url.EncodeToString(name)
		g.Name = &n
	}
	if picture != nil {
		p := b64url.EncodeToString(picture)
		g.Picture = &p
	}
	rows, err := tx.Query(ctx, `SELECT p.id, p.name, p.handle, r.role, r.user_id = $2, r.joined_at, `+chatGroupAgentColumns+`,
		COALESCE(ask.who_may_ask, $3) FROM chat_group_roles r
		LEFT JOIN chat_profiles p ON p.user_id = r.user_id
		`+chatGroupAgentJoinRoles+`
		LEFT JOIN chat_group_agent_askers ask ON ask.group_id = r.group_id AND ask.agent_id = ag.id
		WHERE r.group_id = $1 ORDER BY r.joined_at, r.user_id`, groupID, userID, ChatAgentAskPending)
	if err != nil {
		return ChatGroup{}, fmt.Errorf("economy: chat groups: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p ChatGroupPerson
		var a chatGroupAgentRow
		var whoMayAsk string
		if err := rows.Scan(&p.Person, &p.Name, &p.Handle, &p.Role, &p.You, &p.Since, &a.id, &a.name, &a.owner, &a.ownerName, &whoMayAsk); err != nil {
			return ChatGroup{}, err
		}
		if p.Agent = a.agent(); p.Agent != nil {
			p.Agent.WhoMayAsk = whoMayAsk // B68.102
		}
		g.People = append(g.People, p)
	}
	return g, rows.Err()
}

// ChatGroupDevice is one of a chat's live member devices, for a member's app to trust before it joins by a Welcome or
// merges a Commit (B68.85): whose it is, and the credential and signature key it was registered with, base64url.
type ChatGroupDevice struct {
	DeviceID     string          `json:"device_id"`
	Person       *string         `json:"person"` // their chat profile's id; null for an agent's device
	Agent        *ChatGroupAgent `json:"agent"`  // the AI agent whose device it is, with its owner
	Credential   string          `json:"credential"`
	SignatureKey string          `json:"signature_key"`
}

// ReadChatGroupDevices hands userID's device deviceID, a live member of groupID, the chat's live member devices: those
// not gone from it and not revoked. Public keys only; counted against userID's directory reads (ErrChatDirectoryBusy).
func (s *DualTokenStore) ReadChatGroupDevices(ctx context.Context, workspaceID, userID, deviceID string, groupID []byte) ([]ChatGroupDevice, error) {
	if err := s.countDirectoryRead(ctx, workspaceID, userID); err != nil {
		return nil, err
	}
	tx, _, _, _, err := s.liveChatGroupMember(ctx, userID, deviceID, groupID, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT d.id, p.id, d.credential, d.signature_key, `+chatGroupAgentColumns+` FROM chat_group_members m
		JOIN chat_devices d ON d.id = m.device_id
		LEFT JOIN chat_profiles p ON p.user_id = d.user_id
		LEFT JOIN agent_accounts ag ON d.user_id LIKE 'agent:%' AND ag.id = substr(d.user_id, 7)
		LEFT JOIN chat_profiles agp ON agp.user_id = ag.owner_user_id
		WHERE m.group_id = $1 AND m.left_epoch IS NULL AND d.revoked_at IS NULL ORDER BY m.leaf_index`, groupID)
	if err != nil {
		return nil, fmt.Errorf("economy: chat groups: %w", err)
	}
	defer rows.Close()
	out := []ChatGroupDevice{}
	for rows.Next() {
		var d ChatGroupDevice
		var a chatGroupAgentRow
		var credential, key []byte
		if err := rows.Scan(&d.DeviceID, &d.Person, &credential, &key, &a.id, &a.name, &a.owner, &a.ownerName); err != nil {
			return nil, err
		}
		d.Agent = a.agent()
		d.Credential, d.SignatureKey = b64url.EncodeToString(credential), b64url.EncodeToString(key)
		out = append(out, d)
	}
	return out, rows.Err()
}

// FetchChatGroupEvents hands userID's device deviceID, a live member of groupID, the chat's membership events after
// the id after, from the one that added it on.
func (s *DualTokenStore) FetchChatGroupEvents(ctx context.Context, userID, deviceID string, groupID []byte, after int64) ([]ChatGroupEvent, error) {
	tx, _, _, me, err := s.liveChatGroupMember(ctx, userID, deviceID, groupID, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT e.id, e.seq, e.kind, a.id, s.id, e.created_at, `+chatGroupAgentColumns+`, e.detail FROM chat_group_events e
		LEFT JOIN chat_profiles a ON a.user_id = e.actor_id
		LEFT JOIN chat_profiles s ON s.user_id = e.subject_id
		`+chatGroupAgentJoinEvents+`
		WHERE e.group_id = $1 AND e.id > $2 AND e.seq >= $3 ORDER BY e.id LIMIT $4`, groupID, after, me.joinedSeq, ChatFetchPageMax)
	if err != nil {
		return nil, fmt.Errorf("economy: chat groups: %w", err)
	}
	defer rows.Close()
	out := []ChatGroupEvent{}
	for rows.Next() {
		var e ChatGroupEvent
		var a chatGroupAgentRow
		var detail []byte
		if err := rows.Scan(&e.ID, &e.Seq, &e.Kind, &e.By, &e.Subject, &e.At, &a.id, &a.name, &a.owner, &a.ownerName, &detail); err != nil {
			return nil, err
		}
		e.Agent = a.agent()
		if detail != nil {
			e.Plan = &ChatGroupPlanLine{}
			if err := json.Unmarshal(detail, e.Plan); err != nil {
				return nil, fmt.Errorf("economy: chat groups: %w", err)
			}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// B68.39: an agent among a chat's people, or an event's subject, read beside them by its "agent:<id>".
const chatGroupAgentColumns = `ag.id, ag.name, agp.id, agp.name`

const (
	chatGroupAgentJoinRoles = `LEFT JOIN agent_accounts ag ON r.user_id LIKE 'agent:%' AND ag.id = substr(r.user_id, 7)
		LEFT JOIN chat_profiles agp ON agp.user_id = ag.owner_user_id`
	chatGroupAgentJoinEvents = `LEFT JOIN agent_accounts ag ON e.subject_id LIKE 'agent:%' AND ag.id = substr(e.subject_id, 7)
		LEFT JOIN chat_profiles agp ON agp.user_id = ag.owner_user_id`
)

type chatGroupAgentRow struct{ id, name, owner, ownerName *string }

func (a chatGroupAgentRow) agent() *ChatGroupAgent {
	if a.id == nil {
		return nil
	}
	out := &ChatGroupAgent{ID: *a.id, Label: ChatAgentLabel, Owner: a.owner}
	if a.name != nil {
		out.Name = *a.name
	}
	if a.ownerName != nil {
		out.OwnerName = *a.ownerName
	}
	return out
}
