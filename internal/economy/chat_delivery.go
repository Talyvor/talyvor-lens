package economy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/mlskeys"
)

// chat_delivery.go — B68.22: THE DELIVERY SERVICE FOR ENCRYPTED CHATS (MLS, RFC 9420). STORE AND FORWARD, NEVER OPENED.
//
// A chat is an MLS group of devices (chat_devices, B68.21). Lens keeps each group's epoch and its member devices, and
// stores every message a member device sends under the group's next sequence number for the others to fetch. It reads
// only the public framing MLS defines for the delivery service (internal/mlskeys): the group, the epoch, the content
// type, and of a handshake message (a proposal or a Commit, which the apps send as a PublicMessage) the sender's leaf
// and the Add and Remove proposals. An application message is a PrivateMessage it cannot open.
//
//   - Only a member device of a group posts to it or fetches from it; a device that left fetches up to the Commit that
//     removed it and nothing after.
//   - A Commit is taken only for the group's current epoch: the first wins and moves the epoch on, a later one for the
//     same epoch is ErrChatEpoch (409), so its app merges the winner and commits again. Lens moves the members on from
//     the Removes and then the Adds it names, by value or by the reference of a proposal sent in the epoch, giving
//     each added device the leftmost free leaf as MLS does (section 12.4.2). An added device is a live chat device of
//     someone the sender may chat with (mayChat: their own, or an accepted contact neither blocked, B68.23).
//   - An application message from a person the fetching device's person blocked is never handed to it (B68.23).
//   - The Welcome sent with a Commit that adds goes to the mailboxes of exactly the devices it adds.
//   - A message is kept until every member device fetched past it, or ChatMessageRetention; a Welcome until its device
//     fetched past it, or the same.
//   - Each device makes at most ChatDeliveryPerMinute calls a minute.
//
// Logs count; they never carry a ciphertext, a group's members or who wrote to whom.

const (
	// ChatMessageMaxBytes is the largest message a device sends.
	ChatMessageMaxBytes = 64 << 10
	// ChatWelcomeMaxBytes is the largest Welcome: it carries the group's tree for the device that joins.
	ChatWelcomeMaxBytes = 256 << 10
	// ChatMessageRetention is how long a message or a Welcome is kept when a device never fetches it.
	ChatMessageRetention = 30 * 24 * time.Hour
	// ChatDeliveryPerMinute is how many calls to the delivery service one device makes a minute.
	ChatDeliveryPerMinute = 120
	// ChatFetchPageMax is the most messages one fetch hands back.
	ChatFetchPageMax    = 200
	chatGroupIDMaxBytes = 255
)

var (
	// ErrChatDeliveryInvalid is a message, Welcome or group the delivery service does not take.
	ErrChatDeliveryInvalid = errors.New("economy: chat delivery")
	// ErrChatNotMember is a device that is not a member of the group (or no such group: the same answer).
	ErrChatNotMember = errors.New("economy: this device is not a member of that chat")
	// ErrChatEpoch is a handshake message for an epoch the group has left (or not reached).
	ErrChatEpoch = errors.New("economy: the chat has moved to another epoch: fetch its messages, then send again")
	// ErrChatGroupTaken is a group id that is in use.
	ErrChatGroupTaken = errors.New("economy: a chat with that group id exists")
	// ErrChatAddRefused is a Commit adding a device of someone the sender may not chat with.
	ErrChatAddRefused = errors.New("economy: you can add only the devices of people you can chat with")
	// ErrChatDeliveryBusy is a device that made ChatDeliveryPerMinute calls in this minute.
	ErrChatDeliveryBusy = errors.New("economy: too many chat messages from this device in the last minute: wait a moment")
)

// ChatPosted is where a message was stored.
type ChatPosted struct {
	Seq   int64 `json:"seq"`
	Epoch int64 `json:"epoch"` // the group's epoch after it
	// A Commit's effect, as counts.
	Added   int `json:"added,omitempty"`
	Removed int `json:"removed,omitempty"`
}

// ChatMessage is one stored message as a member device fetches it.
type ChatMessage struct {
	Seq     int64     `json:"seq"`
	Epoch   int64     `json:"epoch"`
	Kind    string    `json:"kind"`    // handshake or application
	Message string    `json:"message"` // the MLSMessage, base64url
	SentAt  time.Time `json:"sent_at"`
}

// ChatMessagePage is a page of a group's messages after a sequence number.
type ChatMessagePage struct {
	Epoch    int64         `json:"epoch"` // the group's epoch now
	Messages []ChatMessage `json:"messages"`
	More     bool          `json:"more"`
}

// ChatWelcome is a Welcome waiting in a device's mailbox.
type ChatWelcome struct {
	ID      int64     `json:"id"`
	GroupID string    `json:"group_id"` // B68.85: the chat it adds the device to, base64url
	Welcome string    `json:"welcome"`  // the MLSMessage, base64url
	SentAt  time.Time `json:"sent_at"`
}

// chatMember is a device's membership of a group.
type chatMember struct {
	leaf       int64
	joinedSeq  int64
	fetchedSeq int64
	leftSeq    *int64
}

// countChatDeliveryCall counts one call by deviceID in this minute, on its own so a refused call counts too, and
// answers ErrChatDeliveryBusy past ChatDeliveryPerMinute.
func (s *DualTokenStore) countChatDeliveryCall(ctx context.Context, deviceID string) error {
	var calls int
	err := s.pool.QueryRow(ctx, `INSERT INTO chat_delivery_calls (device_id, minute, calls) VALUES ($1, date_trunc('minute', now()), 1)
		ON CONFLICT (device_id, minute) DO UPDATE SET calls = chat_delivery_calls.calls + 1 RETURNING calls`, deviceID).Scan(&calls)
	if err != nil {
		return fmt.Errorf("economy: chat delivery: %w", err)
	}
	if calls > ChatDeliveryPerMinute {
		return ErrChatDeliveryBusy
	}
	return nil
}

// liveChatDevice checks deviceID is userID's own live chat device, counts the call, and checks the call carries that
// device's unexpired session token (B50.73): naming a device is not being it.
func (s *DualTokenStore) liveChatDevice(ctx context.Context, userID, deviceID string) error {
	var live, proven bool
	if err := s.pool.QueryRow(ctx, `SELECT true, EXISTS (SELECT 1 FROM chat_device_sessions WHERE token_hash = $3 AND device_id = d.id AND expires_at > now())
		FROM chat_devices d WHERE d.id = $1 AND d.user_id = $2 AND d.revoked_at IS NULL`, deviceID, userID, chatDeviceTokenHash(ctx)).Scan(&live, &proven); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("economy: chat delivery: %w", err)
	}
	if !live {
		return ErrChatDeviceNotFound
	}
	if err := s.countChatDeliveryCall(ctx, deviceID); err != nil {
		return err
	}
	if !proven {
		return ErrChatDeviceUnproven
	}
	return nil
}

// CreateChatGroup records the group groupID its creator, userID's device deviceID, made at epoch 0 with itself at leaf 0.
func (s *DualTokenStore) CreateChatGroup(ctx context.Context, userID, deviceID string, groupID []byte) error {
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
	if err := createChatGroup(ctx, tx, userID, deviceID, groupID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// createChatGroup records groupID inside tx, made by userID's device deviceID at epoch 0 with itself at leaf 0.
func createChatGroup(ctx context.Context, tx pgx.Tx, userID, deviceID string, groupID []byte) error {
	tag, err := tx.Exec(ctx, `INSERT INTO chat_groups (group_id, created_by) VALUES ($1, $2) ON CONFLICT (group_id) DO NOTHING`, groupID, deviceID)
	if err != nil {
		return fmt.Errorf("economy: chat delivery: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrChatGroupTaken
	}
	if _, err := tx.Exec(ctx, `INSERT INTO chat_group_members (group_id, device_id, leaf_index, joined_epoch, joined_seq, fetched_seq)
		VALUES ($1, $2, 0, 0, 0, 0)`, groupID, deviceID); err != nil {
		return fmt.Errorf("economy: chat delivery: %w", err)
	}
	// B68.37: the person who makes a chat is its first admin.
	if _, err := tx.Exec(ctx, `INSERT INTO chat_group_roles (group_id, user_id, role, granted_by) VALUES ($1, $2, 'admin', $2)`,
		groupID, userID); err != nil {
		return fmt.Errorf("economy: chat delivery: %w", err)
	}
	return nil
}

// mayAddToChat is nil when userID may add owner's device to groupID: in a room's group (B68.40) when owner is one of
// the room's people, and in any other when the two may chat or owner asked to join by a link (B68.38).
func mayAddToChat(ctx context.Context, tx pgx.Tx, userID, owner string, groupID []byte, roomGroup bool) error {
	if roomGroup {
		them, err := roomChatStanding(ctx, tx, groupID, owner)
		if err != nil {
			return err
		}
		if !them.reads() {
			return ErrChatRoomAddRefused
		}
		return nil
	}
	ok, err := mayChat(ctx, tx, userID, owner)
	if err == nil && !ok {
		ok, err = chatJoinAsked(ctx, tx, userID, owner, groupID) // B68.38: they asked to join by a link
	}
	if err != nil {
		return err
	} else if !ok {
		return ErrChatAddRefused
	}
	return nil
}

// chatMembership reads deviceID's latest membership of groupID inside tx; ErrChatNotMember when it has none.
func chatMembership(ctx context.Context, tx pgx.Tx, groupID []byte, deviceID string) (chatMember, error) {
	var m chatMember
	err := tx.QueryRow(ctx, `SELECT leaf_index, joined_seq, fetched_seq, left_seq FROM chat_group_members
		WHERE group_id = $1 AND device_id = $2 ORDER BY joined_epoch DESC LIMIT 1`, groupID, deviceID).
		Scan(&m.leaf, &m.joinedSeq, &m.fetchedSeq, &m.leftSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrChatNotMember
	}
	if err != nil {
		return m, fmt.Errorf("economy: chat delivery: %w", err)
	}
	return m, nil
}

// PostChatMessage stores message, an MLSMessage for groupID from userID's device deviceID, for the group's other
// member devices; welcome is the Welcome sent with a Commit that adds, for the devices it adds; media are the ids of
// the photos, files and voice notes an application message carries (B68.24), for its readers to fetch.
func (s *DualTokenStore) PostChatMessage(ctx context.Context, userID, deviceID string, groupID, message, welcome []byte, media []string) (ChatPosted, error) {
	if len(message) == 0 || len(message) > ChatMessageMaxBytes {
		return ChatPosted{}, fmt.Errorf("%w: a message is 1 byte to 64 KB", ErrChatDeliveryInvalid)
	}
	if len(welcome) > ChatWelcomeMaxBytes {
		return ChatPosted{}, fmt.Errorf("%w: a welcome is at most 256 KB", ErrChatDeliveryInvalid)
	}
	m, err := mlskeys.ReadMessage(message)
	if err != nil {
		return ChatPosted{}, fmt.Errorf("%w: %v", ErrChatDeliveryInvalid, err)
	}
	if !bytes.Equal(m.GroupID, groupID) {
		return ChatPosted{}, fmt.Errorf("%w: the message is for another group", ErrChatDeliveryInvalid)
	}
	kind := "handshake"
	switch {
	case m.WireFormat == mlskeys.WirePrivateMessage && m.ContentType == mlskeys.ContentApplication:
		kind = "application"
	case m.WireFormat == mlskeys.WirePrivateMessage:
		return ChatPosted{}, fmt.Errorf("%w: send proposals and commits as a public message, so the chat's members can be followed", ErrChatDeliveryInvalid)
	}
	if len(welcome) > 0 && m.ContentType != mlskeys.ContentCommit {
		return ChatPosted{}, fmt.Errorf("%w: a welcome comes with the commit that adds", ErrChatDeliveryInvalid)
	}
	if len(media) > 0 && kind != "application" {
		return ChatPosted{}, fmt.Errorf("%w: only an application message carries media", ErrChatDeliveryInvalid)
	}
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil {
		return ChatPosted{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ChatPosted{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var epoch, lastSeq int64
	err = tx.QueryRow(ctx, `SELECT epoch, last_seq FROM chat_groups WHERE group_id = $1 FOR UPDATE`, groupID).Scan(&epoch, &lastSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return ChatPosted{}, ErrChatNotMember
	}
	if err != nil {
		return ChatPosted{}, fmt.Errorf("economy: chat delivery: %w", err)
	}
	me, err := chatMembership(ctx, tx, groupID, deviceID)
	if err != nil {
		return ChatPosted{}, err
	}
	if me.leftSeq != nil {
		return ChatPosted{}, ErrChatNotMember
	}
	// B68.40: a room's group follows the room: someone who left it sends nothing, and a viewer, a muted member or a
	// locked or closed room sends no message.
	room, err := roomChatStanding(ctx, tx, groupID, userID)
	if err != nil {
		return ChatPosted{}, err
	}
	if room.linked && !room.reads() {
		return ChatPosted{}, ErrChatNotMember
	}
	if room.linked && kind == "application" && !room.posts() {
		return ChatPosted{}, ErrChatRoomReadOnly
	}
	if m.Epoch > math.MaxInt64 {
		return ChatPosted{}, ErrChatEpoch
	}
	msgEpoch := int64(m.Epoch)
	if msgEpoch > epoch || (kind == "handshake" && msgEpoch != epoch) {
		return ChatPosted{}, ErrChatEpoch
	}
	if kind == "handshake" && int64(m.SenderLeaf) != me.leaf {
		return ChatPosted{}, fmt.Errorf("%w: the message's sender is not this device's leaf", ErrChatDeliveryInvalid)
	}
	seq := lastSeq + 1
	posted := ChatPosted{Seq: seq, Epoch: epoch}

	switch m.ContentType {
	case mlskeys.ContentProposal:
		// B68.39: an agent's key proposes no add and no remove but its own leaving.
		if isChatAgent(userID) && m.Proposal != nil && (m.Proposal.Type == mlskeys.ProposalAdd ||
			(m.Proposal.Type == mlskeys.ProposalRemove && int64(m.Proposal.RemoveLeaf) != me.leaf)) {
			return ChatPosted{}, ErrChatAgentKey
		}
		if _, err := tx.Exec(ctx, `INSERT INTO chat_group_proposals (group_id, epoch, proposal_ref, message) VALUES ($1, $2, $3, $4)
			ON CONFLICT (group_id, proposal_ref) DO NOTHING`, groupID, epoch, m.ProposalRef, message); err != nil {
			return ChatPosted{}, fmt.Errorf("economy: chat delivery: %w", err)
		}
	case mlskeys.ContentCommit:
		added, removed, err := s.applyChatCommit(ctx, tx, userID, groupID, epoch, seq, me.leaf, m.Commit, welcome)
		if err != nil {
			return ChatPosted{}, err
		}
		posted.Epoch, posted.Added, posted.Removed = epoch+1, added, removed
	}
	if _, err := tx.Exec(ctx, `INSERT INTO chat_messages (group_id, seq, sender_device, epoch, kind, ciphertext) VALUES ($1, $2, $3, $4, $5, $6)`,
		groupID, seq, deviceID, msgEpoch, kind, message); err != nil {
		return ChatPosted{}, fmt.Errorf("economy: chat delivery: %w", err)
	}
	if err := nameChatMedia(ctx, tx, userID, groupID, seq, media); err != nil {
		return ChatPosted{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE chat_groups SET last_seq = $2, epoch = $3 WHERE group_id = $1`, groupID, seq, posted.Epoch); err != nil {
		return ChatPosted{}, fmt.Errorf("economy: chat delivery: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return ChatPosted{}, err
	}
	if kind == "application" {
		s.pushChatMessage(ctx, groupID, userID) // B68.26: "New message" to the devices that can read it, once a burst
	}
	return posted, nil
}

// applyChatCommit moves groupID's members on from a Commit at epoch, stored as seq, from the member at senderLeaf:
// first its Removes, then its Adds, each added device at the leftmost free leaf; welcome goes to the added devices.
// B68.37: a sender who is not an admin adds and removes only their own devices, and commits the Remove a person's own
// device proposed to leave; the chat's people and their roles follow (chat_groups.go).
func (s *DualTokenStore) applyChatCommit(ctx context.Context, tx pgx.Tx, userID string, groupID []byte, epoch, seq, senderLeaf int64,
	commit []mlskeys.ProposalOrRef, welcome []byte) (added, removed int, err error) {
	var proposals []*mlskeys.Proposal
	var proposers []int64 // the leaf that proposed each
	for _, p := range commit {
		if p.Proposal != nil {
			proposals = append(proposals, p.Proposal)
			proposers = append(proposers, senderLeaf)
			continue
		}
		var stored []byte
		err := tx.QueryRow(ctx, `SELECT message FROM chat_group_proposals WHERE group_id = $1 AND epoch = $2 AND proposal_ref = $3`,
			groupID, epoch, p.Ref).Scan(&stored)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, 0, fmt.Errorf("%w: the commit names a proposal this chat was not sent in its epoch", ErrChatDeliveryInvalid)
		}
		if err != nil {
			return 0, 0, fmt.Errorf("economy: chat delivery: %w", err)
		}
		sm, err := mlskeys.ReadMessage(stored)
		if err != nil || sm.Proposal == nil {
			return 0, 0, fmt.Errorf("%w: a stored proposal does not read", ErrChatDeliveryInvalid)
		}
		proposals = append(proposals, sm.Proposal)
		proposers = append(proposers, int64(sm.SenderLeaf))
	}

	leaves := map[int64]string{}
	people := map[int64]string{} // each leaf's person
	before, leaving := map[string]bool{}, map[string]bool{}
	rows, err := tx.Query(ctx, `SELECT m.leaf_index, m.device_id, d.user_id FROM chat_group_members m JOIN chat_devices d ON d.id = m.device_id
		WHERE m.group_id = $1 AND m.left_epoch IS NULL`, groupID)
	if err != nil {
		return 0, 0, fmt.Errorf("economy: chat delivery: %w", err)
	}
	for rows.Next() {
		var leaf int64
		var device, person string
		if err := rows.Scan(&leaf, &device, &person); err != nil {
			rows.Close()
			return 0, 0, err
		}
		leaves[leaf], people[leaf], before[person] = device, person, true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	role, err := chatGroupRole(ctx, tx, groupID, userID)
	if err != nil {
		return 0, 0, err
	}
	admin := role == chatRoleAdmin // B68.40: in a room's group, the room's owner and editors (chatGroupRole)
	room, err := roomChatStanding(ctx, tx, groupID, userID)
	if err != nil {
		return 0, 0, err
	}
	// B68.39: an agent's key adds and removes no one.
	if isChatAgent(userID) {
		for _, p := range proposals {
			if p.Type == mlskeys.ProposalAdd || p.Type == mlskeys.ProposalRemove {
				return 0, 0, ErrChatAgentKey
			}
		}
	}

	for i, p := range proposals {
		if p.Type != mlskeys.ProposalRemove {
			continue
		}
		leaf := int64(p.RemoveLeaf)
		if _, ok := leaves[leaf]; !ok || leaf == senderLeaf {
			return 0, 0, fmt.Errorf("%w: the commit removes a leaf that is not another member", ErrChatDeliveryInvalid)
		}
		person, ownGoing := people[leaf], people[leaf] == people[proposers[i]]
		if !admin && person != userID && !ownGoing {
			// B68.39: an agent's owner removes it as an admin does.
			owner := ""
			if isChatAgent(person) {
				if owner, err = chatAgentOwner(ctx, tx, person); err != nil {
					return 0, 0, err
				}
			}
			if owner != userID {
				return 0, 0, ErrChatNotAdmin
			}
		}
		if ownGoing {
			leaving[person] = true
		}
		if _, err := tx.Exec(ctx, `UPDATE chat_group_members SET left_epoch = $3, left_seq = $4
			WHERE group_id = $1 AND leaf_index = $2 AND left_epoch IS NULL`, groupID, leaf, epoch+1, seq); err != nil {
			return 0, 0, fmt.Errorf("economy: chat delivery: %w", err)
		}
		delete(leaves, leaf)
		delete(people, leaf)
		removed++
	}

	var refs [][]byte
	var addedDevices []string
	for _, p := range proposals {
		if p.Type != mlskeys.ProposalAdd {
			continue
		}
		var device, owner string
		err := tx.QueryRow(ctx, `SELECT id, user_id FROM chat_devices WHERE signature_key = $1 AND revoked_at IS NULL`, p.Add.SignatureKey).
			Scan(&device, &owner)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, 0, fmt.Errorf("%w: the commit adds a key package of no live chat device", ErrChatDeliveryInvalid)
		}
		if err != nil {
			return 0, 0, fmt.Errorf("economy: chat delivery: %w", err)
		}
		if isChatAgent(owner) {
			// B68.39: an agent is added by its owner only, admin or not, and by no one else.
			agentOwner, err := chatAgentOwner(ctx, tx, owner)
			if err != nil {
				return 0, 0, err
			}
			if agentOwner == "" || agentOwner != userID {
				return 0, 0, ErrChatAgentNotOwner
			}
		} else {
			if !admin && owner != userID {
				return 0, 0, ErrChatNotAdmin
			}
			if err := mayAddToChat(ctx, tx, userID, owner, groupID, room.linked); err != nil {
				return 0, 0, err
			}
		}
		for _, d := range leaves {
			if d == device {
				return 0, 0, fmt.Errorf("%w: the commit adds a device that is a member", ErrChatDeliveryInvalid)
			}
		}
		leaf := int64(0)
		for ; ; leaf++ {
			if _, taken := leaves[leaf]; !taken {
				break
			}
		}
		leaves[leaf], people[leaf] = device, owner
		if _, err := tx.Exec(ctx, `INSERT INTO chat_group_members (group_id, device_id, leaf_index, joined_epoch, joined_seq, fetched_seq)
			VALUES ($1, $2, $3, $4, $5, $5)`, groupID, device, leaf, epoch+1, seq); err != nil {
			return 0, 0, fmt.Errorf("economy: chat delivery: %w", err)
		}
		refs = append(refs, mlskeys.KeyPackageRef(p.Add.Raw))
		addedDevices = append(addedDevices, device)
		added++
	}

	if added > 0 || len(welcome) > 0 {
		if added == 0 {
			return 0, 0, fmt.Errorf("%w: a welcome comes with a commit that adds", ErrChatDeliveryInvalid)
		}
		if len(welcome) == 0 {
			return 0, 0, fmt.Errorf("%w: a commit that adds comes with its welcome", ErrChatDeliveryInvalid)
		}
		w, err := mlskeys.ReadWelcome(welcome)
		if err != nil {
			return 0, 0, fmt.Errorf("%w: %v", ErrChatDeliveryInvalid, err)
		}
		if !sameRefs(w.KeyPackages, refs) {
			return 0, 0, fmt.Errorf("%w: the welcome is not for exactly the devices the commit adds", ErrChatDeliveryInvalid)
		}
		for _, device := range addedDevices {
			if _, err := tx.Exec(ctx, `INSERT INTO chat_welcomes (device_id, group_id, welcome) VALUES ($1, $2, $3)`,
				device, groupID, welcome); err != nil {
				return 0, 0, fmt.Errorf("economy: chat delivery: %w", err)
			}
		}
	}
	after := map[string]bool{}
	for _, person := range people {
		after[person] = true
	}
	if err := moveChatGroupPeople(ctx, tx, groupID, seq, userID, before, after, leaving); err != nil {
		return 0, 0, err
	}
	// A new epoch voids the proposals of the last.
	if _, err := tx.Exec(ctx, `DELETE FROM chat_group_proposals WHERE group_id = $1`, groupID); err != nil {
		return 0, 0, fmt.Errorf("economy: chat delivery: %w", err)
	}
	return added, removed, nil
}

// sameRefs reports whether a and b hold the same references, in any order.
func sameRefs(a, b [][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	sorted := func(in [][]byte) [][]byte {
		out := append([][]byte(nil), in...)
		sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i], out[j]) < 0 })
		return out
	}
	sa, sb := sorted(a), sorted(b)
	for i := range sa {
		if !bytes.Equal(sa[i], sb[i]) {
			return false
		}
	}
	return true
}

// FetchChatMessages hands userID's device deviceID up to limit of groupID's messages after the sequence number
// after, oldest first. Asking for the messages after a number says the device has those up to it: once every member
// device has, they are deleted. A device that left gets nothing after the Commit that removed it.
func (s *DualTokenStore) FetchChatMessages(ctx context.Context, userID, deviceID string, groupID []byte, after int64, limit int) (ChatMessagePage, error) {
	if limit <= 0 || limit > ChatFetchPageMax {
		limit = ChatFetchPageMax
	}
	if after < 0 {
		after = 0
	}
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil {
		return ChatMessagePage{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ChatMessagePage{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	page := ChatMessagePage{Messages: []ChatMessage{}}
	var lastSeq int64
	err = tx.QueryRow(ctx, `SELECT epoch, last_seq FROM chat_groups WHERE group_id = $1`, groupID).Scan(&page.Epoch, &lastSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return ChatMessagePage{}, ErrChatNotMember
	}
	if err != nil {
		return ChatMessagePage{}, fmt.Errorf("economy: chat delivery: %w", err)
	}
	me, err := chatMembership(ctx, tx, groupID, deviceID)
	if err != nil {
		return ChatMessagePage{}, err
	}
	// B68.40: someone who left a room reads nothing more from its group.
	if room, err := roomChatStanding(ctx, tx, groupID, userID); err != nil {
		return ChatMessagePage{}, err
	} else if room.linked && !room.reads() {
		return ChatMessagePage{}, ErrChatNotMember
	}
	upTo := lastSeq
	if me.leftSeq != nil {
		upTo = *me.leftSeq
	}
	from := max(after, me.joinedSeq)
	// B68.23: what a person this device's person blocked sends doesn't reach it. Handshakes still do, so the device
	// keeps the chat's epochs; MLS lets a member skip application messages.
	rows, err := tx.Query(ctx, `SELECT m.seq, m.epoch, m.kind, m.ciphertext, m.created_at FROM chat_messages m
		WHERE m.group_id = $1 AND m.seq > $2 AND m.seq <= $3
		  AND NOT (m.kind = 'application' AND EXISTS (SELECT 1 FROM chat_devices d JOIN chat_blocks b ON b.blocked_id = d.user_id
			WHERE d.id = m.sender_device AND b.blocker_id = $5))
		ORDER BY m.seq LIMIT $4`, groupID, from, upTo, limit+1, userID)
	if err != nil {
		return ChatMessagePage{}, fmt.Errorf("economy: chat delivery: %w", err)
	}
	for rows.Next() {
		var msg ChatMessage
		var body []byte
		if err := rows.Scan(&msg.Seq, &msg.Epoch, &msg.Kind, &body, &msg.SentAt); err != nil {
			rows.Close()
			return ChatMessagePage{}, err
		}
		msg.Message = b64url.EncodeToString(body)
		page.Messages = append(page.Messages, msg)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ChatMessagePage{}, err
	}
	if len(page.Messages) > limit {
		page.Messages, page.More = page.Messages[:limit], true
	}
	if fetched := min(from, upTo); fetched > me.fetchedSeq {
		if _, err := tx.Exec(ctx, `UPDATE chat_group_members SET fetched_seq = $3
			WHERE group_id = $1 AND device_id = $2 AND joined_seq = $4`, groupID, deviceID, fetched, me.joinedSeq); err != nil {
			return ChatMessagePage{}, fmt.Errorf("economy: chat delivery: %w", err)
		}
		// Every member device has the messages up to the least of their fetched marks: those go.
		if _, err := tx.Exec(ctx, `DELETE FROM chat_messages WHERE group_id = $1
			AND seq <= (SELECT min(fetched_seq) FROM chat_group_members WHERE group_id = $1 AND left_epoch IS NULL)`, groupID); err != nil {
			return ChatMessagePage{}, fmt.Errorf("economy: chat delivery: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return ChatMessagePage{}, err
	}
	s.chatPushSeen(ctx, deviceID) // B68.26: it fetched, so the next message pushes it again
	return page, nil
}

// FetchChatWelcomes hands userID's device deviceID the Welcomes in its mailbox after the id after; asking for those
// after an id deletes the ones up to it.
func (s *DualTokenStore) FetchChatWelcomes(ctx context.Context, userID, deviceID string, after int64) ([]ChatWelcome, error) {
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil {
		return nil, err
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM chat_welcomes WHERE device_id = $1 AND id <= $2`, deviceID, after); err != nil {
		return nil, fmt.Errorf("economy: chat delivery: %w", err)
	}
	rows, err := s.pool.Query(ctx, `SELECT id, group_id, welcome, created_at FROM chat_welcomes WHERE device_id = $1 AND id > $2 ORDER BY id LIMIT $3`,
		deviceID, after, ChatFetchPageMax)
	if err != nil {
		return nil, fmt.Errorf("economy: chat delivery: %w", err)
	}
	defer rows.Close()
	out := []ChatWelcome{}
	for rows.Next() {
		var w ChatWelcome
		var group, body []byte
		if err := rows.Scan(&w.ID, &group, &body, &w.SentAt); err != nil {
			return nil, err
		}
		w.GroupID, w.Welcome = b64url.EncodeToString(group), b64url.EncodeToString(body)
		out = append(out, w)
	}
	return out, rows.Err()
}

// SweepChatDelivery deletes the messages, Welcomes and membership events (B68.37) older than ChatMessageRetention,
// the media older than ChatMediaRetention (B68.24), and the rate limit's rows older than an hour. deleted counts the
// messages, Welcomes, events and media.
func (s *DualTokenStore) SweepChatDelivery(ctx context.Context) (deleted int64, err error) {
	cutoff := time.Now().Add(-ChatMessageRetention)
	tag, err := s.pool.Exec(ctx, `DELETE FROM chat_messages WHERE created_at < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("economy: chat delivery sweep: %w", err)
	}
	deleted = tag.RowsAffected()
	if tag, err = s.pool.Exec(ctx, `DELETE FROM chat_welcomes WHERE created_at < $1`, cutoff); err != nil {
		return deleted, fmt.Errorf("economy: chat delivery sweep: %w", err)
	}
	deleted += tag.RowsAffected()
	// B68.37: a chat's membership events go when its messages would.
	if tag, err = s.pool.Exec(ctx, `DELETE FROM chat_group_events WHERE created_at < $1`, cutoff); err != nil {
		return deleted, fmt.Errorf("economy: chat delivery sweep: %w", err)
	}
	deleted += tag.RowsAffected()
	media, err := s.sweepChatMedia(ctx)
	if err != nil {
		return deleted, err
	}
	deleted += media
	if _, err := s.pool.Exec(ctx, `DELETE FROM chat_delivery_calls WHERE minute < now() - interval '1 hour'`); err != nil {
		return deleted, fmt.Errorf("economy: chat delivery sweep: %w", err)
	}
	return deleted, nil
}
