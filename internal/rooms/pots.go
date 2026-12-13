package rooms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/talyvor/lens/internal/economy"
)

// pots.go — B68.41: A GROUP'S POT ON ITS ROOM'S WALLET (Talyvor Chat Phase 3, CHAT-DESIGN.md screen 6).
//
// A room has at most one pot: the room's wallet, held in one currency, with a goal its bar fills toward and the split
// agreed up front — equal, or set shares — shown on every add. Its owner opens it. A group chat without a room gets
// one when an admin of the chat opens its pot: a private room owned by them, its encrypted group the chat, its people
// the chat's people (the chat's other admins its editors), so nobody already in the chat is left out of it.
//
// Every member adds to the pot (economy.AddToPotSigned) and sees who added what, never anyone's balance; paying from
// it is the wallet's (MaySpend), and only its owner returns it.

// PotDraft is how a pot is opened: its currency, its goal, and the split agreed up front — equal, or set shares by
// member workspace in basis points summing to 10,000.
type PotDraft struct {
	Currency  string         `json:"currency"`
	GoalMinor int64          `json:"goal_minor"`
	Split     string         `json:"split"` // equal (default) or set
	Shares    map[string]int `json:"shares,omitempty"`
}

// GroupPotDraft opens a pot for a group chat without a room, with the room's title.
type GroupPotDraft struct {
	Title string `json:"title"`
	PotDraft
}

const (
	PotSplitEqual = "equal"
	PotSplitSet   = "set"
)

// Pot is a room's pot as one of its members reads it.
type Pot struct {
	RoomID    string         `json:"room_id"`
	Currency  string         `json:"currency"`
	GoalMinor int64          `json:"goal_minor"`
	Split     string         `json:"split"`
	Shares    map[string]int `json:"shares,omitempty"`
	// SplitLine is the split agreed up front, in the one line shown under the pot and on every add.
	SplitLine string     `json:"split_line"`
	Owner     bool       `json:"owner"` // the caller owns the pot: it returns it
	ClosedAt  *time.Time `json:"closed_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`

	OwnerWorkspaceID string `json:"-"`
	WalletAgentID    string `json:"-"`
	RoomStatus       string `json:"-"`
}

// Money is the pot as the money layer pays into and out of it.
func (p Pot) Money() economy.RoomPot {
	return economy.RoomPot{RoomID: p.RoomID, OwnerWorkspaceID: p.OwnerWorkspaceID, WalletAgentID: p.WalletAgentID, Currency: p.Currency}
}

// WhyNotAdd says why nothing is added to the pot now, or "".
func (p Pot) WhyNotAdd() string {
	switch {
	case p.ClosedAt != nil:
		return "This pot was returned and closed, so it takes nothing more."
	case p.RoomStatus != Open:
		return "This room is " + p.RoomStatus + ", so its pot takes nothing more."
	}
	return ""
}

func (d *PotDraft) check() error {
	d.Currency = strings.ToUpper(strings.TrimSpace(d.Currency))
	if _, ok := economy.MoneyCurrencies[d.Currency]; !ok {
		return invalid("a pot is held in GBP, EUR, USD or USDC, not %q", d.Currency)
	}
	if d.GoalMinor < 0 {
		return invalid("a pot's goal_minor is 0 or more")
	}
	switch d.Split {
	case "", PotSplitEqual:
		d.Split, d.Shares = PotSplitEqual, nil
	case PotSplitSet:
		sum := 0
		for ws, bps := range d.Shares {
			if ws == "" || bps <= 0 || bps > 10_000 {
				return invalid("each set share is a member's workspace and 1 to 10,000 basis points")
			}
			sum += bps
		}
		if sum != 10_000 {
			return invalid("set shares sum to 10,000 basis points, not %d", sum)
		}
	default:
		return invalid("a pot's split is equal or set, not %q", d.Split)
	}
	return nil
}

// checkShareMembers refuses set shares naming a workspace that is not one of the room's live members, in tx.
func checkShareMembers(ctx context.Context, tx pgx.Tx, roomID string, d PotDraft) error {
	for ws := range d.Shares {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM room_members WHERE room_id = $1 AND workspace_id = $2 AND removed_at IS NULL)`,
			roomID, ws).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return invalid("a set share names %s, who is not in the room", ws)
		}
	}
	return nil
}

func insertPot(ctx context.Context, tx pgx.Tx, roomID, user string, d PotDraft) error {
	shares, err := json.Marshal(d.Shares)
	if err != nil {
		return err
	}
	if d.Shares == nil {
		shares = []byte("{}")
	}
	_, err = tx.Exec(ctx, `INSERT INTO room_pots (room_id, currency, goal_minor, split, shares, opened_by) VALUES ($1, $2, $3, $4, $5, $6)`,
		roomID, d.Currency, d.GoalMinor, d.Split, string(shares), user)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return fmt.Errorf("%w: this room has its pot", ErrConflict)
	}
	return err
}

// OpenPot opens roomID's pot, for its owner actor (user the person acting): ErrNotFound to anyone not in the room,
// ErrForbidden to its other members, and ErrConflict for a room that is not open or has its pot.
func (s *Store) OpenPot(ctx context.Context, actor, user, roomID string, d PotDraft) (Pot, error) {
	if err := d.check(); err != nil {
		return Pot{}, err
	}
	// The owner, first: nobody else's call opens a wallet for an older room.
	if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return ownerOpens(ctx, tx, actor, roomID) }); err != nil {
		return Pot{}, potErr(err)
	}
	if err := s.ensureWallet(ctx, roomID); err != nil {
		return Pot{}, err
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := ownerOpens(ctx, tx, actor, roomID); err != nil {
			return err
		}
		if err := checkShareMembers(ctx, tx, roomID, d); err != nil {
			return err
		}
		return insertPot(ctx, tx, roomID, user, d)
	})
	if err != nil {
		return Pot{}, potErr(err)
	}
	return s.Pot(ctx, actor, roomID)
}

// ownerOpens holds roomID in tx and refuses anyone but its owner, actor, opening its pot, and a room that is not open.
func ownerOpens(ctx context.Context, tx pgx.Tx, actor, roomID string) error {
	r, err := lockRoomAny(ctx, tx, roomID)
	if err != nil {
		return err
	}
	me, ok, err := member(ctx, tx, roomID, actor)
	switch {
	case err != nil:
		return err
	case !ok:
		return fmt.Errorf("%w: no such room", ErrNotFound)
	case me.Role != RoleOwner:
		return forbidden("only the room’s owner opens its pot")
	case r.Status != Open:
		return fmt.Errorf("%w: the room is %s", ErrConflict, r.Status)
	}
	return nil
}

// OpenGroupPot opens a pot for the group chat groupID, which has no room yet, for user, one of its admins, acting for
// ws: a private room owned by ws whose encrypted group is the chat, with the chat's people in it — its other admins as
// editors — and the pot on its wallet. ErrNotFound to anyone not in the chat, ErrForbidden to a member who is not its
// admin, ErrConflict for a chat that has its room.
func (s *Store) OpenGroupPot(ctx context.Context, ws, user string, groupID []byte, d GroupPotDraft) (Pot, error) {
	if err := d.check(); err != nil {
		return Pot{}, err
	}
	var role string
	var people int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE((SELECT role FROM chat_group_roles WHERE group_id = $1 AND user_id = $2), ''),
		(SELECT count(*) FROM chat_group_roles WHERE group_id = $1 AND user_id NOT LIKE 'agent:%')`, groupID, user).Scan(&role, &people)
	switch {
	case err != nil:
		return Pot{}, fmt.Errorf("rooms: the group's pot: %w", err)
	case role == "":
		return Pot{}, fmt.Errorf("%w: no such chat", ErrNotFound)
	case role != "admin":
		return Pot{}, forbidden("only an admin of the chat opens its pot")
	}
	var linked bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM rooms WHERE chat_group_id = $1)`, groupID).Scan(&linked); err != nil {
		return Pot{}, fmt.Errorf("rooms: the group's pot: %w", err)
	}
	if linked {
		return Pot{}, fmt.Errorf("%w: this chat has its room: open the pot there", ErrConflict)
	}
	p, err := s.LimitsOf(ctx, s.pool, ws)
	if err != nil {
		return Pot{}, err
	}
	if err := s.refuse(p, "members_per_room", "your", people-1); err != nil {
		return Pot{}, err
	}
	title := strings.TrimSpace(d.Title)
	if title == "" {
		title = "The pot"
	}
	room, err := s.Create(ctx, ws, user, Draft{Title: title, Visibility: Private})
	if err != nil {
		return Pot{}, err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := lockRoomAny(ctx, tx, room.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE rooms SET chat_group_id = $2 WHERE id = $1`, room.ID, groupID); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return fmt.Errorf("%w: this chat has its room: open the pot there", ErrConflict)
			}
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO room_members (room_id, workspace_id, user_id, role, may_spend, terms_version)
			SELECT $1, p.workspace_id, g.user_id, CASE g.role WHEN 'admin' THEN 'editor' ELSE 'member' END, false, 1
			FROM chat_group_roles g JOIN chat_profiles p ON p.user_id = g.user_id
			WHERE g.group_id = $2 AND g.user_id NOT LIKE 'agent:%' AND g.user_id <> $3 AND p.workspace_id <> $4
			ON CONFLICT (room_id, workspace_id) DO NOTHING`, room.ID, groupID, user, ws); err != nil {
			return err
		}
		if err := syncChatRoles(ctx, tx, room.ID); err != nil {
			return err
		}
		if err := checkShareMembers(ctx, tx, room.ID, d.PotDraft); err != nil {
			return err
		}
		return insertPot(ctx, tx, room.ID, user, d.PotDraft)
	})
	if err != nil {
		// The room opened above has no group, people or pot: close it, so it is never mistaken for the chat's.
		_, _ = s.pool.Exec(context.WithoutCancel(ctx), `UPDATE rooms SET status = 'closed' WHERE id = $1 AND chat_group_id IS NULL`, room.ID)
		return Pot{}, potErr(err)
	}
	return s.Pot(ctx, ws, room.ID)
}

// Pot is roomID's pot as viewer, one of the room's members, reads it: ErrNotFound to anyone else, and for a room
// without a pot.
func (s *Store) Pot(ctx context.Context, viewer, roomID string) (Pot, error) {
	var p Pot
	var shares []byte
	var wallet *string
	var members int
	err := s.pool.QueryRow(ctx, `SELECT p.room_id, p.currency, p.goal_minor, p.split, p.shares, p.closed_at, p.created_at,
			r.owner_workspace_id, r.wallet_agent_id, r.status,
			(SELECT count(*) FROM room_members m WHERE m.room_id = r.id AND m.removed_at IS NULL)
		FROM room_pots p JOIN rooms r ON r.id = p.room_id
		WHERE p.room_id = $1 AND EXISTS (SELECT 1 FROM room_members m WHERE m.room_id = r.id AND m.workspace_id = $2 AND m.removed_at IS NULL)`,
		roomID, viewer).Scan(&p.RoomID, &p.Currency, &p.GoalMinor, &p.Split, &shares, &p.ClosedAt, &p.CreatedAt,
		&p.OwnerWorkspaceID, &wallet, &p.RoomStatus, &members)
	if errors.Is(err, pgx.ErrNoRows) {
		return Pot{}, fmt.Errorf("%w: no such pot", ErrNotFound)
	}
	if err != nil {
		return Pot{}, fmt.Errorf("rooms: the pot: %w", err)
	}
	if wallet == nil {
		return Pot{}, fmt.Errorf("%w: the room has no wallet yet: its owner opens the room to make one", ErrConflict)
	}
	p.WalletAgentID, p.Owner = *wallet, viewer == p.OwnerWorkspaceID
	if p.Split == PotSplitSet {
		if err := json.Unmarshal(shares, &p.Shares); err != nil {
			return Pot{}, fmt.Errorf("rooms: the pot: %w", err)
		}
		p.SplitLine = "Set shares, agreed up front"
	} else {
		p.SplitLine = fmt.Sprintf("Split equally between %d", members)
	}
	return p, nil
}

// ClosePot closes roomID's pot once its owner has returned it: it takes no more adds.
func (s *Store) ClosePot(ctx context.Context, roomID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE room_pots SET closed_at = COALESCE(closed_at, now()) WHERE room_id = $1`, roomID)
	return err
}

func potErr(err error) error {
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrForbidden) || errors.Is(err, ErrConflict) || errors.Is(err, ErrInvalid) ||
		errors.Is(err, ErrPlanLimit) {
		return err
	}
	return fmt.Errorf("rooms: the pot: %w", err)
}
