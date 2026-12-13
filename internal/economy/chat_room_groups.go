package economy

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// chat_room_groups.go — B68.40: A ROOM'S MESSAGES ON AN ENCRYPTED GROUP (Talyvor Chat Phase 3).
//
// A room gets one encrypted group, linked by rooms.chat_group_id. The room's owner's device makes it, and the room's
// people — the person who joined for each live member workspace (room_members.user_id) — are its people:
//
//   - The room's owner and editors are the group's admins, whatever chat_group_roles held; only they commit adding or
//     removing other people's devices.
//   - An admin adds the devices of the room's people only, contacts or not; anyone else's is ErrChatRoomAddRefused.
//   - A person who leaves the room, or is removed or banned from it, reads and sends nothing in the group from then on,
//     before any Commit removes their devices; RoomChatGroup lists them for an admin's device to remove.
//   - A viewer, a muted member, and everyone in a locked or closed room sends no application message (ErrChatRoomReadOnly).
//   - An agent is in the group only while its owner is one of the room's people.
//
// Lens stores and forwards the group's messages as for any chat, and cannot read them.

var (
	// ErrChatRoomNotOwner is someone other than the room's owner making its group.
	ErrChatRoomNotOwner = errors.New("economy: only the room's owner makes its encrypted group")
	// ErrChatRoomLinked is a room that has its group.
	ErrChatRoomLinked = errors.New("economy: this room has its encrypted group")
	// ErrChatRoomNotFound is a room the caller is not in (or no such room: the same answer).
	ErrChatRoomNotFound = errors.New("economy: no such room")
	// ErrChatRoomAddRefused is a Commit adding a device of someone who is not in the room.
	ErrChatRoomAddRefused = errors.New("economy: a room's chat adds only the devices of the room's members")
	// ErrChatRoomReadOnly is a message from a viewer, a muted member, or into a locked or closed room.
	ErrChatRoomReadOnly = errors.New("economy: you can't send messages in this room")
	// ErrChatRoomLinks is an invite link to a room's chat: its people are the room's, who join the room.
	ErrChatRoomLinks = errors.New("economy: a room's chat has no invite links: invite people to the room")
	// ErrChatRoomRoles is a role changed in a room's chat: its admins are the room's owner and editors.
	ErrChatRoomRoles = errors.New("economy: in a room's chat the admins are the room's owner and editors: change it on the room")
)

// roomStanding is a person's place in the room a group is linked to.
type roomStanding struct {
	linked bool   // the group is a room's
	roomID string // that room
	role   string // owner, editor, member or viewer; "" for someone not in the room
	muted  bool
	status string // the room's: open, locked or closed
}

func (r roomStanding) reads() bool { return r.role != "" }
func (r roomStanding) admin() bool { return r.role == "owner" || r.role == "editor" }
func (r roomStanding) posts() bool {
	return r.reads() && r.role != "viewer" && !r.muted && r.status == "open"
}

// roomChatStanding is person's standing in the room groupID is linked to, inside q; linked false when no room has it.
// An agent stands as its owner does.
func roomChatStanding(ctx context.Context, q pgx.Tx, groupID []byte, person string) (roomStanding, error) {
	if isChatAgent(person) {
		owner, err := chatAgentOwner(ctx, q, person)
		if err != nil {
			return roomStanding{}, err
		}
		person = owner
	}
	var st roomStanding
	err := q.QueryRow(ctx, `SELECT r.id, r.status, COALESCE(m.role, ''), COALESCE(m.muted, false) FROM rooms r
		LEFT JOIN LATERAL (SELECT rm.role, rm.muted_at IS NOT NULL AS muted FROM room_members rm
			WHERE rm.room_id = r.id AND rm.removed_at IS NULL AND rm.user_id = $2 AND rm.user_id <> ''
			ORDER BY CASE rm.role WHEN 'owner' THEN 0 WHEN 'editor' THEN 1 WHEN 'member' THEN 2 ELSE 3 END, rm.muted_at IS NOT NULL
			LIMIT 1) m ON true
		WHERE r.chat_group_id = $1`, groupID, person).Scan(&st.roomID, &st.status, &st.role, &st.muted)
	if errors.Is(err, pgx.ErrNoRows) {
		return roomStanding{}, nil
	}
	if err != nil {
		return roomStanding{}, fmt.Errorf("economy: room chat: %w", err)
	}
	st.linked = true
	return st, nil
}

// CreateRoomChatGroup makes groupID, as CreateChatGroup does, on userID's device deviceID and links it to roomID,
// whose owner userID must be: ErrChatRoomNotOwner for another of its people, ErrChatRoomNotFound for anyone else, and
// ErrChatRoomLinked once the room has its group.
func (s *DualTokenStore) CreateRoomChatGroup(ctx context.Context, userID, deviceID, roomID string, groupID []byte) error {
	if len(groupID) == 0 || len(groupID) > chatGroupIDMaxBytes {
		return fmt.Errorf("%w: a group id is 1 to %d bytes", ErrChatDeliveryInvalid, chatGroupIDMaxBytes)
	}
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var linked bool
	var role string
	err = tx.QueryRow(ctx, `SELECT r.chat_group_id IS NOT NULL, COALESCE((SELECT m.role FROM room_members m
			WHERE m.room_id = r.id AND m.user_id = $2 AND m.user_id <> '' AND m.removed_at IS NULL
			ORDER BY m.role = 'owner' DESC LIMIT 1), '')
		FROM rooms r WHERE r.id = $1 FOR UPDATE OF r`, roomID, userID).Scan(&linked, &role)
	switch {
	case errors.Is(err, pgx.ErrNoRows) || (err == nil && role == ""):
		return ErrChatRoomNotFound
	case err != nil:
		return fmt.Errorf("economy: room chat: %w", err)
	case role != "owner":
		return ErrChatRoomNotOwner
	case linked:
		return ErrChatRoomLinked
	}
	if err := createChatGroup(ctx, tx, userID, deviceID, groupID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE rooms SET chat_group_id = $2 WHERE id = $1`, roomID, groupID); err != nil {
		return fmt.Errorf("economy: room chat: %w", err)
	}
	return tx.Commit(ctx)
}

// RoomChatPerson is one of the people an admin's device adds to or removes from a room's group.
type RoomChatPerson struct {
	Person *string         `json:"person"`          // their chat profile's id; null for someone who has none
	Agent  *ChatGroupAgent `json:"agent,omitempty"` // an AI agent, with its owner
	Leaves []int64         `json:"leaves,omitempty"`
}

// RoomChat is a room's group as one of the room's people reads it: what their app needs to follow the room.
type RoomChat struct {
	GroupID string `json:"group_id"` // base64url
	Epoch   int64  `json:"epoch"`
	Admin   bool   `json:"admin"` // the caller commits adds and removes
	// ToAdd is the room's people with a live chat device who are not in the group yet, for an admin's device to add.
	ToAdd []RoomChatPerson `json:"to_add"`
	// ToRemove is the people in the group who are no longer in the room, with their leaves, for an admin's device to remove.
	ToRemove []RoomChatPerson `json:"to_remove"`
}

// RoomChatGroup is roomID's group as userID, one of the room's people, reads it: ErrChatRoomNotFound for anyone else,
// and for a room without a group.
func (s *DualTokenStore) RoomChatGroup(ctx context.Context, userID, roomID string) (RoomChat, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return RoomChat{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var groupID []byte
	err = tx.QueryRow(ctx, `SELECT chat_group_id FROM rooms WHERE id = $1 AND chat_group_id IS NOT NULL`, roomID).Scan(&groupID)
	if errors.Is(err, pgx.ErrNoRows) {
		return RoomChat{}, ErrChatRoomNotFound
	}
	if err != nil {
		return RoomChat{}, fmt.Errorf("economy: room chat: %w", err)
	}
	st, err := roomChatStanding(ctx, tx, groupID, userID)
	if err != nil {
		return RoomChat{}, err
	}
	if !st.reads() {
		return RoomChat{}, ErrChatRoomNotFound
	}
	out := RoomChat{GroupID: b64url.EncodeToString(groupID), Admin: st.admin(), ToAdd: []RoomChatPerson{}, ToRemove: []RoomChatPerson{}}
	if err := tx.QueryRow(ctx, `SELECT epoch FROM chat_groups WHERE group_id = $1`, groupID).Scan(&out.Epoch); err != nil {
		return RoomChat{}, fmt.Errorf("economy: room chat: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT p.id, m.user_id FROM room_members m
		LEFT JOIN chat_profiles p ON p.user_id = m.user_id
		WHERE m.room_id = $1 AND m.removed_at IS NULL AND m.user_id <> ''
		  AND EXISTS (SELECT 1 FROM chat_devices d WHERE d.user_id = m.user_id AND d.revoked_at IS NULL)
		  AND NOT EXISTS (SELECT 1 FROM chat_group_roles g WHERE g.group_id = $2 AND g.user_id = m.user_id)
		ORDER BY m.user_id`, st.roomID, groupID)
	if err != nil {
		return RoomChat{}, fmt.Errorf("economy: room chat: %w", err)
	}
	for rows.Next() {
		var p RoomChatPerson
		var user string
		if err := rows.Scan(&p.Person, &user); err != nil {
			rows.Close()
			return RoomChat{}, err
		}
		out.ToAdd = append(out.ToAdd, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return RoomChat{}, err
	}
	// Everyone in the group, with their live leaves, to weigh against the room.
	type inGroup struct {
		user   string
		person RoomChatPerson
	}
	var people []inGroup
	rows, err = tx.Query(ctx, `SELECT r.user_id, p.id, `+chatGroupAgentColumns+`,
			COALESCE((SELECT array_agg(gm.leaf_index ORDER BY gm.leaf_index) FROM chat_group_members gm JOIN chat_devices d ON d.id = gm.device_id
				WHERE gm.group_id = r.group_id AND gm.left_epoch IS NULL AND d.user_id = r.user_id), '{}')
		FROM chat_group_roles r LEFT JOIN chat_profiles p ON p.user_id = r.user_id
		`+chatGroupAgentJoinRoles+`
		WHERE r.group_id = $1 ORDER BY r.joined_at, r.user_id`, groupID)
	if err != nil {
		return RoomChat{}, fmt.Errorf("economy: room chat: %w", err)
	}
	for rows.Next() {
		var g inGroup
		var a chatGroupAgentRow
		if err := rows.Scan(&g.user, &g.person.Person, &a.id, &a.name, &a.owner, &a.ownerName, &g.person.Leaves); err != nil {
			rows.Close()
			return RoomChat{}, err
		}
		g.person.Agent = a.agent()
		people = append(people, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return RoomChat{}, err
	}
	for _, g := range people {
		them, err := roomChatStanding(ctx, tx, groupID, g.user)
		if err != nil {
			return RoomChat{}, err
		}
		if !them.reads() {
			out.ToRemove = append(out.ToRemove, g.person)
		}
	}
	return out, nil
}
