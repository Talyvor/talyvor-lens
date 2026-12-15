package economy

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/screening"
	"github.com/talyvor/lens/internal/workspace"
)

// plan_pots.go — B69.11: THE PLAN'S POT. SHARES HELD IN EACH PAYER'S OWN ACCOUNT UNTIL THE OWNER'S YES BOOKS THE PLAN.
//
// The owner opens a pot for a plan they locked (B69.10) in a group it is shared into (OpenPlanPot): its total is the
// plan's chosen items not yet booked, in one currency, split among the group's people in member order, with a due date
// no later than the plan's prices hold. The split is equal, by item (only the people at an item pay for it) or custom,
// and it changes only before anyone has paid (SetPlanPotSplit). Every split adds up exactly to the total in minor
// units: what an equal division leaves goes one unit each to the first payers in member order.
//
// PAYING A SHARE. Each person pays their own share (PayPlanShare), signed with their passkey or phone key over a
// challenge naming the pot, the plan, the payer, the account, the share and the amount (PlanShareChallenge). The share
// is HELD, not moved: one entry from the payer's own account to a hold account in the payer's own workspace, so the
// money stays theirs and Talyvor pools nothing of a group's before a booking. A share is paid once: its entry's key is
// the pot, the payer, the share and the amount, and a share already paid moves nothing more.
//
// THE OWNER'S YES. When the owner's signed plan approval (B69.9) covers a booking of the plan, every share must be held;
// then, in the booking's own transaction, each share moves once as a payment from its payer to the plan's own account
// under the agent (screened and walled as a payment to a person is), and that booking and the plan's next ones pay from
// there, for this plan only (movePlanPotTx). A share not yet paid books nothing.
//
// GIVING IT BACK. A plan cancelled by its owner (CancelPlanPot), or not booked by the time its prices hold
// (ReleaseLapsedPlanPots), releases every hold to the account it came from, in full. Once the pot moved, what the
// plan's account still holds when the plan is booked or cancelled goes back to each payer in proportion to their share,
// rounded down, and what the rounding leaves goes to the owner's own account, recorded on the pot: nothing is created.
// Everyone in the group reads who has paid and each share, never a balance.

var (
	// ErrPlanPot is a pot asked for in a way it cannot be: a plan with nothing to pay, a split that does not add up, a
	// share paid for another amount.
	ErrPlanPot = errors.New("economy: the plan's pot")
	// ErrPlanPotNotFound is a plan with no pot open, or a pot the caller has no share in.
	ErrPlanPotNotFound = errors.New("economy: this plan has no pot open")
	// ErrPlanPotClosed is a change to a pot that took its first share, or a share paid to a pot that no longer takes any.
	ErrPlanPotClosed = errors.New("economy: the plan's pot no longer changes")
	// ErrPlanPotUnpaid is a booking under the owner's yes before every share is held.
	ErrPlanPotUnpaid = errors.New("economy: the plan books once every share of its pot is paid")
)

// The splits of a pot.
const (
	PlanSplitEqual  = "equal"
	PlanSplitByItem = "by_item"
	PlanSplitCustom = "custom"
)

// The states of a pot, and why it closed.
const (
	PlanPotOpen     = "open"     // taking shares
	PlanPotMoved    = "moved"    // paid to the plan's account at the owner's yes
	PlanPotReleased = "released" // every hold given back before it moved
	PlanPotSettled  = "settled"  // what the plan did not use given back after it moved

	PlanPotCancelled = "cancelled"
	PlanPotLapsed    = "lapsed"
	PlanPotBooked    = "booked"
)

// PlanPotSplit is how a pot is split: equal; by item, naming the people (chat profile ids) at each chosen item; or
// custom, naming each person's amount.
type PlanPotSplit struct {
	Split   string              `json:"split"`
	Items   map[string][]string `json:"items,omitempty"`
	Amounts map[string]int64    `json:"amounts,omitempty"`
}

// PlanPotShare is one person's share, as the group reads it: who, how much, and whether it is paid. Never a balance.
type PlanPotShare struct {
	Person      string     `json:"person"` // their chat profile's id
	Name        string     `json:"name"`
	AmountMinor int64      `json:"amount_minor"`
	Currency    string     `json:"currency"`
	Paid        bool       `json:"paid"`
	PaidAt      *time.Time `json:"paid_at,omitempty"`
	BackMinor   int64      `json:"back_minor,omitempty"` // given back to them once the pot closed
	Mine        bool       `json:"mine,omitempty"`

	userID, payerWS, payerAccount, holdAccount string
	position                                   int
	itemParts                                  map[string]int64 // B69.12: split by item, what they paid of each item
}

// PlanPot is a plan's pot as its owner and the group read it.
type PlanPot struct {
	ID         string         `json:"id"`
	PlanID     string         `json:"plan_id"`
	Title      string         `json:"title"`
	GroupID    string         `json:"group_id"` // base64url
	Currency   string         `json:"currency"`
	TotalMinor int64          `json:"total_minor"`
	Split      string         `json:"split"`
	DueAt      time.Time      `json:"due_at"`
	HoldsUntil time.Time      `json:"holds_until"`
	Status     string         `json:"status"`
	ClosedWhy  string         `json:"closed_why,omitempty"`
	Paid       int            `json:"paid"`
	Shares     []PlanPotShare `json:"shares"`
	CreatedAt  time.Time      `json:"created_at"`

	workspaceID, agentID, accountID string
	group                           []byte
}

// PlanSharePayment is a person's payment of their share: the account it is held from ("" for their account in the
// pot's currency), and the share's amount and currency, which must be the share's.
type PlanSharePayment struct {
	AccountID   string `json:"account_id,omitempty"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
}

const planPotCols = `p.id, p.plan_id, pl.title, p.group_id, p.currency, p.total_minor, p.split, p.due_at, p.holds_until, p.status, p.closed_why,
	p.created_at, p.workspace_id, p.agent_id, COALESCE(p.account_id, '')`

func scanPlanPot(row pgx.Row) (PlanPot, error) {
	var p PlanPot
	err := row.Scan(&p.ID, &p.PlanID, &p.Title, &p.group, &p.Currency, &p.TotalMinor, &p.Split, &p.DueAt, &p.HoldsUntil, &p.Status, &p.ClosedWhy,
		&p.CreatedAt, &p.workspaceID, &p.agentID, &p.accountID)
	p.GroupID = b64url.EncodeToString(p.group)
	return p, err
}

const (
	planPotQuery = `SELECT ` + planPotCols + ` FROM plan_pots p JOIN plans pl ON pl.id = p.plan_id WHERE p.plan_id = $1 AND p.workspace_id = $2
		AND (NOT $3 OR p.status IN ('open', 'moved')) ORDER BY p.status IN ('open', 'moved') DESC, p.created_at DESC LIMIT 1`
	planPotLockedQuery = planPotQuery + ` FOR UPDATE OF p`

	planPotSharesQuery = `SELECT s.user_id, COALESCE(cp.id, ''), COALESCE(cp.name, ''), s.amount_minor, s.currency, s.paid_at, s.back_minor,
		COALESCE(s.payer_workspace_id, ''), COALESCE(s.payer_account_id, ''), COALESCE(s.hold_account_id, ''), s.position,
		s.item_parts::text FROM plan_pot_shares s LEFT JOIN chat_profiles cp ON cp.user_id = s.user_id WHERE s.pot_id = $1 ORDER BY s.position`
	planPotSharesLockedQuery = planPotSharesQuery + ` FOR UPDATE OF s`
)

// planPotOf reads planID's live pot (open or moved) in workspaceID, its row locked with lock; its newest when none is
// live and live is false. ErrPlanPotNotFound when there is none.
func planPotOf(ctx context.Context, q pgxDB, workspaceID, planID string, live, lock bool) (PlanPot, error) {
	var row pgx.Row
	if lock {
		row = q.QueryRow(ctx, planPotLockedQuery, planID, workspaceID, live)
	} else {
		row = q.QueryRow(ctx, planPotQuery, planID, workspaceID, live)
	}
	p, err := scanPlanPot(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrPlanPotNotFound
	}
	if err != nil {
		return p, fmt.Errorf("economy: the plan's pot: %w", err)
	}
	return p, nil
}

// withShares reads p's shares in member order, viewer's marked as theirs.
func (p *PlanPot) withShares(ctx context.Context, q pgxDB, viewer string, lock bool) error {
	var rows pgx.Rows
	var err error
	if lock {
		rows, err = q.Query(ctx, planPotSharesLockedQuery, p.ID)
	} else {
		rows, err = q.Query(ctx, planPotSharesQuery, p.ID)
	}
	if err != nil {
		return fmt.Errorf("economy: the plan's pot: %w", err)
	}
	defer rows.Close()
	p.Shares, p.Paid = []PlanPotShare{}, 0
	for rows.Next() {
		var sh PlanPotShare
		var itemParts string
		if err := rows.Scan(&sh.userID, &sh.Person, &sh.Name, &sh.AmountMinor, &sh.Currency, &sh.PaidAt, &sh.BackMinor, &sh.payerWS,
			&sh.payerAccount, &sh.holdAccount, &sh.position, &itemParts); err != nil {
			return fmt.Errorf("economy: the plan's pot: %w", err)
		}
		if err := json.Unmarshal([]byte(itemParts), &sh.itemParts); err != nil {
			return fmt.Errorf("economy: the plan's pot: %w", err)
		}
		sh.Paid, sh.Mine = sh.PaidAt != nil, viewer != "" && sh.userID == viewer
		if sh.Paid {
			p.Paid++
		}
		p.Shares = append(p.Shares, sh)
	}
	return rows.Err()
}

// potItem is a chosen item a pot pays for.
type potItem struct {
	id    string
	minor int64
}

// planPotTotal is what a pot for p pays: its chosen items not yet booked, in one currency.
func planPotTotal(p Plan) (string, int64, []potItem, error) {
	var currency string
	var total int64
	var items []potItem
	for _, it := range p.Items {
		if it.State != PlanItemChosen || it.Price == nil || it.Price.Minor <= 0 {
			continue
		}
		if currency != "" && it.Price.Currency != currency {
			return "", 0, nil, fmt.Errorf("%w: one pot is in one currency; this plan's chosen items are in %s and %s", ErrPlanPot, currency, it.Price.Currency)
		}
		currency, total = it.Price.Currency, total+it.Price.Minor
		items = append(items, potItem{id: it.ID, minor: it.Price.Minor})
	}
	if total == 0 {
		return "", 0, nil, fmt.Errorf("%w: nothing chosen in this plan costs anything to book, so there is nothing to split", ErrPlanPot)
	}
	return currency, total, items, nil
}

// equalParts divides minor among n: what the division leaves goes one unit each to the first.
func equalParts(minor int64, n int) []int64 {
	out := make([]int64, n)
	base, left := minor/int64(n), minor%int64(n)
	for i := range out {
		out[i] = base
		if int64(i) < left {
			out[i]++
		}
	}
	return out
}

// splitPot is what each of members (user ids, in member order) pays of total, split as in says, people naming them by
// their chat profile ids (person → user). It adds up exactly to total. Split by item, it answers too what each pays of
// each item (B69.12: a refund of an item goes back to the people who paid for it); otherwise each paid for every item
// in proportion to their share, and that is nil.
func splitPot(total int64, currency string, items []potItem, members []string, people map[string]string, in PlanPotSplit) ([]int64, []map[string]int64, error) {
	at := make(map[string]int, len(members))
	for i, u := range members {
		at[u] = i
	}
	member := func(person string) (int, error) {
		if i, ok := at[people[person]]; ok && people[person] != "" {
			return i, nil
		}
		return 0, fmt.Errorf("%w: %q is not one of the group's people", ErrPlanPot, person)
	}
	out := make([]int64, len(members))
	var byItem []map[string]int64
	switch in.Split {
	case PlanSplitEqual, "":
		copy(out, equalParts(total, len(members)))
	case PlanSplitByItem:
		byItem = make([]map[string]int64, len(members))
		if len(in.Items) != len(items) {
			return nil, nil, fmt.Errorf("%w: a split by item names the people at each of the plan's %d chosen items", ErrPlanPot, len(items))
		}
		for _, it := range items {
			who, ok := in.Items[it.id]
			if !ok || len(who) == 0 {
				return nil, nil, fmt.Errorf("%w: a split by item names the people at item %s", ErrPlanPot, it.id)
			}
			idx := make([]int, 0, len(who))
			for _, person := range who {
				i, err := member(person)
				if err != nil {
					return nil, nil, err
				}
				if slices.Contains(idx, i) {
					return nil, nil, fmt.Errorf("%w: item %s names %q twice", ErrPlanPot, it.id, person)
				}
				idx = append(idx, i)
			}
			slices.Sort(idx) // what is left over goes to the first in member order
			for k, part := range equalParts(it.minor, len(idx)) {
				out[idx[k]] += part
				if byItem[idx[k]] == nil {
					byItem[idx[k]] = map[string]int64{}
				}
				byItem[idx[k]][it.id] = part
			}
		}
	case PlanSplitCustom:
		var sum int64
		for person, minor := range in.Amounts {
			i, err := member(person)
			if err != nil {
				return nil, nil, err
			}
			if minor < 0 || minor > total {
				return nil, nil, fmt.Errorf("%w: each amount is between 0 and the total", ErrPlanPot)
			}
			out[i] = minor
			sum += minor
		}
		if sum != total {
			return nil, nil, fmt.Errorf("%w: a custom split adds up to %s, the plan's total; these add up to %s", ErrPlanPot,
				Money(total, currency), Money(sum, currency))
		}
	default:
		return nil, nil, fmt.Errorf("%w: a split is equal, by_item or custom, not %q", ErrPlanPot, in.Split)
	}
	return out, byItem, nil
}

// potMembers are groupID's people in member order, and each one's chat profile id → user id.
func potMembers(ctx context.Context, tx pgx.Tx, groupID []byte) ([]string, map[string]string, error) {
	rows, err := tx.Query(ctx, `SELECT r.user_id, COALESCE(cp.id, '') FROM chat_group_roles r LEFT JOIN chat_profiles cp ON cp.user_id = r.user_id
		WHERE r.group_id = $1 ORDER BY r.joined_at, r.user_id`, groupID)
	if err != nil {
		return nil, nil, fmt.Errorf("economy: the plan's pot: %w", err)
	}
	defer rows.Close()
	var members []string
	people := map[string]string{}
	for rows.Next() {
		var user, person string
		if err := rows.Scan(&user, &person); err != nil {
			return nil, nil, fmt.Errorf("economy: the plan's pot: %w", err)
		}
		members = append(members, user)
		if person != "" {
			people[person] = user
		}
	}
	return members, people, rows.Err()
}

// writeShares replaces pot's shares with members' parts, and what each pays of each item when split by item, leaving
// out anyone who pays nothing.
func writeShares(ctx context.Context, tx pgx.Tx, pot PlanPot, members []string, parts []int64, byItem []map[string]int64) error {
	if _, err := tx.Exec(ctx, `DELETE FROM plan_pot_shares WHERE pot_id = $1`, pot.ID); err != nil {
		return fmt.Errorf("economy: the plan's pot: %w", err)
	}
	for i, u := range members {
		if parts[i] == 0 {
			continue
		}
		itemParts := []byte("{}")
		if byItem != nil && byItem[i] != nil {
			var err error
			if itemParts, err = json.Marshal(byItem[i]); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO plan_pot_shares (pot_id, user_id, position, workspace_id, amount_minor, currency, item_parts)
			VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb)`, pot.ID, u, i, pot.workspaceID, parts[i], pot.Currency, string(itemParts)); err != nil {
			return fmt.Errorf("economy: the plan's pot: %w", err)
		}
	}
	return nil
}

// OpenPlanPot opens, by the owner's user id by, the pot of workspaceID's plan planID in groupID: the plan is locked and
// shared there, its total its chosen items not yet booked, split as in says among the group's people, due at dueAt (nil:
// when its prices stop holding, which it may not pass).
func (s *DualTokenStore) OpenPlanPot(ctx context.Context, workspaceID, planID, by string, groupID []byte, dueAt *time.Time, in PlanPotSplit) (PlanPot, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PlanPot{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := openPlan(ctx, tx, workspaceID, "", planID)
	if err != nil {
		return PlanPot{}, err
	}
	if p.Locked == nil {
		return PlanPot{}, fmt.Errorf("%w: lock the plan first, so its prices hold while the group pays", ErrPlanPot)
	}
	var shared bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM plan_group_shares WHERE plan_id = $1 AND group_id = $2 AND workspace_id = $3)`,
		planID, groupID, workspaceID).Scan(&shared); err != nil {
		return PlanPot{}, fmt.Errorf("economy: the plan's pot: %w", err)
	}
	if !shared {
		return PlanPot{}, ErrPlanNotInGroup
	}
	if _, err := planPotOf(ctx, tx, workspaceID, planID, true, false); err == nil {
		return PlanPot{}, fmt.Errorf("%w: this plan has its pot", ErrPlanPotClosed)
	} else if !errors.Is(err, ErrPlanPotNotFound) {
		return PlanPot{}, err
	}
	currency, total, items, err := planPotTotal(p)
	if err != nil {
		return PlanPot{}, err
	}
	due := p.Locked.Until
	if dueAt != nil {
		if dueAt.After(due) || !dueAt.After(time.Now()) {
			return PlanPot{}, fmt.Errorf("%w: the shares are due before %s, when the plan's prices stop holding", ErrPlanPot, due.UTC().Format(time.RFC3339))
		}
		due = *dueAt
	}
	members, people, err := potMembers(ctx, tx, groupID)
	if err != nil {
		return PlanPot{}, err
	}
	if len(members) == 0 {
		return PlanPot{}, ErrPlanNotInGroup
	}
	parts, byItem, err := splitPot(total, currency, items, members, people, in)
	if err != nil {
		return PlanPot{}, err
	}
	pot := PlanPot{ID: "ppot_" + strings.ReplaceAll(uuid.NewString(), "-", ""), Currency: currency, workspaceID: workspaceID}
	if _, err := tx.Exec(ctx, `INSERT INTO plan_pots (id, plan_id, workspace_id, agent_id, group_id, currency, total_minor, split, due_at, holds_until, opened_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`, pot.ID, planID, workspaceID, p.AgentID, groupID, currency, total,
		cmp.Or(in.Split, PlanSplitEqual), due, p.Locked.Until, by); err != nil {
		return PlanPot{}, fmt.Errorf("economy: the plan's pot: %w", err)
	}
	if err := writeShares(ctx, tx, pot, members, parts, byItem); err != nil {
		return PlanPot{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return PlanPot{}, err
	}
	return s.PlanPotOf(ctx, workspaceID, planID)
}

// SetPlanPotSplit splits workspaceID's plan planID's open pot again as in says, among the group's people now: only
// before anyone has paid (ErrPlanPotClosed after).
func (s *DualTokenStore) SetPlanPotSplit(ctx context.Context, workspaceID, planID string, in PlanPotSplit) (PlanPot, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PlanPot{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := openPlan(ctx, tx, workspaceID, "", planID)
	if err != nil {
		return PlanPot{}, err
	}
	pot, err := planPotOf(ctx, tx, workspaceID, planID, true, true)
	if err != nil {
		return PlanPot{}, err
	}
	if err := pot.withShares(ctx, tx, "", true); err != nil {
		return PlanPot{}, err
	}
	if pot.Status != PlanPotOpen || pot.Paid > 0 {
		return PlanPot{}, fmt.Errorf("%w: the split changes only before anyone has paid", ErrPlanPotClosed)
	}
	_, total, items, err := planPotTotal(p)
	if err != nil {
		return PlanPot{}, err
	}
	if total != pot.TotalMinor {
		return PlanPot{}, fmt.Errorf("%w: the plan's total changed since its pot opened", ErrPlanPotClosed)
	}
	members, people, err := potMembers(ctx, tx, pot.group)
	if err != nil {
		return PlanPot{}, err
	}
	parts, byItem, err := splitPot(total, pot.Currency, items, members, people, in)
	if err != nil {
		return PlanPot{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE plan_pots SET split = $2, updated_at = now() WHERE id = $1`, pot.ID, cmp.Or(in.Split, PlanSplitEqual)); err != nil {
		return PlanPot{}, fmt.Errorf("economy: the plan's pot: %w", err)
	}
	if err := writeShares(ctx, tx, pot, members, parts, byItem); err != nil {
		return PlanPot{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return PlanPot{}, err
	}
	return s.PlanPotOf(ctx, workspaceID, planID)
}

// PlanPotOf reads workspaceID's plan planID's pot, its live one or else its newest, as its owner reads it.
func (s *DualTokenStore) PlanPotOf(ctx context.Context, workspaceID, planID string) (PlanPot, error) {
	if _, err := s.GetPlan(ctx, workspaceID, planID); err != nil {
		return PlanPot{}, err
	}
	pot, err := planPotOf(ctx, s.pool, workspaceID, planID, false, false)
	if err != nil {
		return pot, err
	}
	return pot, pot.withShares(ctx, s.pool, "", false)
}

// memberPot is planID's pot in groupID as userID, one of its people, reads it inside tx: the plan still shared there
// and its owner still in it. ErrPlanNotInGroup for anyone else.
func memberPot(ctx context.Context, tx pgx.Tx, userID string, groupID []byte, planID string, lock bool) (PlanPot, error) {
	var workspaceID string
	err := tx.QueryRow(ctx, `SELECT s.workspace_id FROM plan_group_shares s JOIN plans p ON p.id = s.plan_id
		JOIN agent_accounts a ON a.id = p.agent_id AND a.workspace_id = p.workspace_id
		WHERE s.plan_id = $1 AND s.group_id = $2
		  AND EXISTS (SELECT 1 FROM chat_group_roles r WHERE r.group_id = s.group_id AND r.user_id = a.owner_user_id)`, planID, groupID).Scan(&workspaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlanPot{}, ErrPlanNotInGroup
	}
	if err != nil {
		return PlanPot{}, fmt.Errorf("economy: the plan's pot: %w", err)
	}
	if role, err := chatGroupRole(ctx, tx, groupID, userID); err != nil {
		return PlanPot{}, err
	} else if role == "" {
		return PlanPot{}, ErrPlanNotInGroup
	}
	pot, err := planPotOf(ctx, tx, workspaceID, planID, false, lock)
	if err != nil {
		return pot, err
	}
	if !slices.Equal(pot.group, groupID) {
		return pot, ErrPlanPotNotFound
	}
	return pot, pot.withShares(ctx, tx, userID, lock)
}

// GroupPlanPot is planID's pot in groupID as userID, one of the group's people, reads it: who has paid and each
// share, never a balance.
func (s *DualTokenStore) GroupPlanPot(ctx context.Context, userID string, groupID []byte, planID string) (PlanPot, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PlanPot{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return memberPot(ctx, tx, userID, groupID, planID, false)
}

// planSharePurpose binds a challenge to one share's payment exactly as asked: the pot, the plan, the payer, the
// account, the share and the amount.
func planSharePurpose(pot PlanPot, userID, payerWS string, in PlanSharePayment) string {
	h := sha256.Sum256([]byte(strings.Join([]string{pot.ID, pot.PlanID, userID, payerWS, in.AccountID, strconv.FormatInt(in.AmountMinor, 10),
		in.Currency}, "\x00")))
	return "plan_share:" + hex.EncodeToString(h[:])
}

func (in *PlanSharePayment) normalise(sh PlanPotShare) error {
	in.AccountID, in.Currency = strings.TrimSpace(in.AccountID), strings.ToUpper(strings.TrimSpace(in.Currency))
	if in.AmountMinor != sh.AmountMinor || in.Currency != sh.Currency {
		return fmt.Errorf("%w: your share is %s", ErrPlanPot, Money(sh.AmountMinor, sh.Currency))
	}
	return nil
}

// myShare is userID's share of pot.
func (pot PlanPot) myShare(userID string) (PlanPotShare, error) {
	i := slices.IndexFunc(pot.Shares, func(sh PlanPotShare) bool { return sh.userID == userID })
	if i < 0 {
		return PlanPotShare{}, fmt.Errorf("%w: you have no share in it", ErrPlanPotNotFound)
	}
	return pot.Shares[i], nil
}

// PlanShareChallenge issues the challenge userID's payment of their share in of planID's pot in groupID, from
// payerWS's account, is signed over, and payerWS's passkeys that may sign it; its device keys sign it too.
func (s *DualTokenStore) PlanShareChallenge(ctx context.Context, payerWS, userID string, groupID []byte, planID string, in PlanSharePayment) (string, []string, PlanPotShare, error) {
	pot, err := s.GroupPlanPot(ctx, userID, groupID, planID)
	if err != nil {
		return "", nil, PlanPotShare{}, err
	}
	sh, err := pot.myShare(userID)
	if err != nil {
		return "", nil, sh, err
	}
	if err := in.normalise(sh); err != nil {
		return "", nil, sh, err
	}
	keys, err := s.ListPasskeys(ctx, payerWS)
	if err != nil {
		return "", nil, sh, err
	}
	creds := []string{}
	for _, k := range keys {
		creds = append(creds, k.CredentialID)
	}
	c, err := s.newChallenge(ctx, payerWS, planSharePurpose(pot, userID, payerWS, in))
	return c, creds, sh, err
}

// PayPlanShare holds userID's share of planID's pot in groupID from payerWS's own account, signed with a over
// PlanShareChallenge's challenge: the money goes to a hold account in payerWS, not to anyone. A share already paid
// moves nothing more, and answers as it was paid (replayed true).
func (s *DualTokenStore) PayPlanShare(ctx context.Context, payerWS, userID string, groupID []byte, planID string, in PlanSharePayment, a *passkey.Assertion) (PlanPotShare, bool, error) {
	keys, err := workspaceKeys(ctx, s.pool, payerWS)
	if err != nil {
		return PlanPotShare{}, false, err
	}
	if keys == 0 {
		return PlanPotShare{}, false, ErrPersonFirstPaymentKey
	}
	if a == nil {
		return PlanPotShare{}, false, ErrPaymentUnsigned
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PlanPotShare{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	pot, err := memberPot(ctx, tx, userID, groupID, planID, true)
	if err != nil {
		return PlanPotShare{}, false, err
	}
	sh, err := pot.myShare(userID)
	if err != nil {
		return sh, false, err
	}
	if sh.Paid { // paid once: nothing more moves
		return sh, true, nil
	}
	if err := in.normalise(sh); err != nil {
		return sh, false, err
	}
	if pot.Status != PlanPotOpen {
		return sh, false, fmt.Errorf("%w: it takes no more shares", ErrPlanPotClosed)
	}
	if !pot.HoldsUntil.After(time.Now()) {
		return sh, false, fmt.Errorf("%w: the plan's prices no longer hold, so it takes no more shares", ErrPlanPotClosed)
	}
	// B25.1: a share held now must be able to move to the owner at the yes.
	if payerWS != pot.workspaceID {
		if err := workspace.CheckMoneyWall(ctx, tx, payerWS, pot.workspaceID); err != nil {
			return sh, false, err
		}
	}
	if err := checkMoneySide(ctx, tx, payerWS, "currency", moneyKindOf(pot.Currency)); err != nil {
		return sh, false, err
	}
	if err := liveKeyFirst(ctx, tx, payerWS, FundingTest); err != nil {
		return sh, false, err
	}
	if err := s.authorizeSignedTx(ctx, tx, payerWS, planSharePurpose(pot, userID, payerWS, in), a, ErrPaymentUnsigned); err != nil {
		return sh, false, err
	}
	var from string
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'company'
		AND currency = $2 AND status = 'open' AND ($3 = '' OR id = $3) ORDER BY created_at LIMIT 1), '')`, payerWS, pot.Currency, in.AccountID).Scan(&from); err != nil {
		return sh, false, fmt.Errorf("economy: the plan's pot: %w", err)
	}
	if from == "" {
		return sh, false, fmt.Errorf("%w: no open %s account to pay your share from", ErrMoneyAccountNotFound, pot.Currency)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM money_accounts WHERE id = $1 FOR UPDATE`, from); err != nil {
		return sh, false, fmt.Errorf("economy: the plan's pot: %w", err)
	}
	var held int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(balance_minor), 0)::bigint FROM money_account_balances WHERE account_id = $1 AND funding = $2`,
		from, FundingTest).Scan(&held); err != nil {
		return sh, false, fmt.Errorf("economy: the plan's pot: %w", err)
	}
	if held < sh.AmountMinor {
		return sh, false, fmt.Errorf("%w: the account holds %s, and your share is %s", ErrAgentFunds, Money(held, pot.Currency), Money(sh.AmountMinor, pot.Currency))
	}
	hold, err := routeAccount(ctx, tx, payerWS, pot.Currency, MoneyHold, "plan_pot:"+pot.ID, "Held for "+pot.Title)
	if err != nil {
		return sh, false, err
	}
	key := "plan_share:" + pot.ID + ":" + userID + ":" + strconv.FormatInt(sh.AmountMinor, 10) + ":" + pot.Currency
	e, err := postMoneyTx(ctx, tx, MoneyEntry{WorkspaceID: payerWS, Capability: CapabilityCurrencyAccounts, Kind: "plan_share_hold", IdempotencyKey: key,
		Funding: FundingTest, Memo: "Held for " + pot.Title + " until it is booked", Postings: []MoneyPosting{
			{AccountID: from, AmountMinor: -sh.AmountMinor, Currency: pot.Currency},
			{AccountID: hold, AmountMinor: sh.AmountMinor, Currency: pot.Currency}}}, noPartnerPostings)
	if err != nil {
		return sh, false, err
	}
	if err := tx.QueryRow(ctx, `UPDATE plan_pot_shares SET payer_workspace_id = $3, payer_account_id = $4, hold_account_id = $5, hold_entry_id = $6,
		paid_at = now() WHERE pot_id = $1 AND user_id = $2 AND paid_at IS NULL RETURNING paid_at`, pot.ID, userID, payerWS, from, hold, e.ID).Scan(&sh.PaidAt); err != nil {
		return sh, false, fmt.Errorf("economy: the plan's pot: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return sh, false, err
	}
	sh.Paid = true
	return sh, false, nil
}

// ownerFullName is who a share's payment to workspaceID is screened against.
func (s *DualTokenStore) ownerFullName(ctx context.Context, q pgxDB, workspaceID string) (string, error) {
	full, err := verifiedPersonName(ctx, q, workspaceID, "")
	if err != nil || full != "" {
		return full, err
	}
	return s.accountShownName(ctx, workspaceID)
}

// movePlanPotTx moves, inside the booking's tx, every held share of workspaceID's plan planID's pot to the plan's own
// account under agentID, once, when the owner's signed plan approval covers a booking in currency: each share one
// payment from its payer to the agent's account, screened and walled as a payment to a person is, set aside at once in
// the plan's account. It answers the plan's account the booking
// pays from: "" when the plan has no live pot. Not every share held: ErrPlanPotUnpaid, and nothing moves.
func (s *DualTokenStore) movePlanPotTx(ctx context.Context, tx pgx.Tx, workspaceID, agentID, planID, currency string) (string, error) {
	pot, err := planPotOf(ctx, tx, workspaceID, planID, true, true)
	if errors.Is(err, ErrPlanPotNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if pot.Status == PlanPotMoved {
		return pot.accountID, nil
	}
	if pot.Currency != currency {
		return "", fmt.Errorf("%w: its pot is in %s, not %s", ErrPlanPot, pot.Currency, currency)
	}
	if err := pot.withShares(ctx, tx, "", true); err != nil {
		return "", err
	}
	if pot.Paid < len(pot.Shares) {
		return "", fmt.Errorf("%w: %d of %d shares are paid", ErrPlanPotUnpaid, pot.Paid, len(pot.Shares))
	}
	agentAcct, err := openAgentAccount(ctx, tx, workspaceID, agentID, currency)
	if err != nil {
		return "", err
	}
	if agentAcct == "" {
		return "", fmt.Errorf("%w: the agent has no open %s account for the plan's pot to be paid to", ErrMoneyAccountNotFound, currency)
	}
	var parent *string
	if err := tx.QueryRow(ctx, `SELECT parent_account_id FROM money_accounts WHERE id = $1`, agentAcct).Scan(&parent); err != nil {
		return "", fmt.Errorf("economy: the plan's pot: %w", err)
	}
	acct := "macc_" + uuid.NewString()
	if _, err := tx.Exec(ctx, `INSERT INTO money_accounts (id, workspace_id, agent_id, currency, purpose, name, parent_account_id)
		VALUES ($1, $2, $3, $4, 'pot', $5, $6)`, acct, workspaceID, agentID, currency, "For "+pot.Title, parent); err != nil {
		return "", fmt.Errorf("economy: the plan's pot: %w", err)
	}
	owner := ""
	for _, sh := range pot.Shares {
		key := "plan_share_move:" + pot.ID + ":" + sh.userID + ":" + strconv.FormatInt(sh.AmountMinor, 10) + ":" + currency
		if sh.payerWS != workspaceID { // a payment from one person to another, as pay-a-person makes it
			if err := workspace.CheckMoneyWall(ctx, tx, sh.payerWS, workspaceID); err != nil {
				return "", err
			}
			if err := checkMoneySide(ctx, tx, workspaceID, "to", moneyKindOf(currency)); err != nil {
				return "", err
			}
			if s.screener == nil {
				return "", fmt.Errorf("%w: no screener is set, so no money moves to a person", partners.ErrScreeningUnavailable)
			}
			if owner == "" {
				if owner, err = s.ownerFullName(ctx, tx, workspaceID); err != nil {
					return "", err
				}
			}
			if err := s.screener.ScreenPayment(ctx, screening.Payment{WorkspaceID: sh.payerWS, ID: key, Capability: CapabilityCurrencyAccounts,
				Direction: "out", Counterparty: owner, AmountMinor: sh.AmountMinor, Currency: currency, Funding: FundingTest}); err != nil {
				return "", err
			}
		}
		e, err := postMoneyTx(ctx, tx, MoneyEntry{WorkspaceID: sh.payerWS, Capability: CapabilityCurrencyAccounts, Kind: "plan_share_payment",
			IdempotencyKey: key, Funding: FundingTest, Memo: "Your share of " + pot.Title, payeeWorkspaceID: workspaceID, Postings: []MoneyPosting{
				{AccountID: sh.holdAccount, AmountMinor: -sh.AmountMinor, Currency: currency},
				{AccountID: agentAcct, AmountMinor: sh.AmountMinor, Currency: currency}}}, noPartnerPostings)
		if errors.Is(err, ErrPayeeCannotBePaid) {
			return "", ErrPersonCannotBePaid
		}
		if err != nil {
			return "", err
		}
		// Paid to the agent, and set aside in the same transaction for this plan only: its account under the agent.
		if _, err := postMoneyTx(ctx, tx, MoneyEntry{WorkspaceID: workspaceID, Capability: CapabilityCurrencyAccounts, Kind: "plan_pot_set_aside",
			IdempotencyKey: "plan_share_aside:" + pot.ID + ":" + sh.userID, Funding: FundingTest, Memo: "For " + pot.Title + " only",
			Postings: []MoneyPosting{
				{AccountID: agentAcct, AmountMinor: -sh.AmountMinor, Currency: currency},
				{AccountID: acct, AmountMinor: sh.AmountMinor, Currency: currency}}}, noPartnerPostings); err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, `UPDATE plan_pot_shares SET moved_entry_id = $3 WHERE pot_id = $1 AND user_id = $2`, pot.ID, sh.userID, e.ID); err != nil {
			return "", fmt.Errorf("economy: the plan's pot: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE plan_pots SET status = 'moved', account_id = $2, updated_at = now() WHERE id = $1`, pot.ID, acct); err != nil {
		return "", fmt.Errorf("economy: the plan's pot: %w", err)
	}
	return acct, nil
}

// closePlanPotTx gives back, inside tx, what pot holds for its payers, because why: before it moved, every hold in full
// to the account it came from; after, what the plan's account still holds, to each payer in proportion to their share,
// rounded down, and what the rounding leaves to the owner's own account. pot's row is locked.
func (s *DualTokenStore) closePlanPotTx(ctx context.Context, tx pgx.Tx, pot PlanPot, why string) error {
	if err := pot.withShares(ctx, tx, "", true); err != nil {
		return err
	}
	status := PlanPotReleased
	if pot.Status == PlanPotOpen {
		for _, sh := range pot.Shares {
			if !sh.Paid {
				continue
			}
			e, err := postMoneyTx(ctx, tx, MoneyEntry{WorkspaceID: sh.payerWS, Capability: CapabilityCurrencyAccounts, Kind: "plan_share_release",
				IdempotencyKey: "plan_share_release:" + pot.ID + ":" + sh.userID, Funding: FundingTest, Memo: "Released: " + pot.Title + " was not booked",
				Postings: []MoneyPosting{
					{AccountID: sh.holdAccount, AmountMinor: -sh.AmountMinor, Currency: pot.Currency},
					{AccountID: sh.payerAccount, AmountMinor: sh.AmountMinor, Currency: pot.Currency}}}, noPartnerPostings)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE plan_pot_shares SET back_entry_id = $3, back_minor = $4 WHERE pot_id = $1 AND user_id = $2`,
				pot.ID, sh.userID, e.ID, sh.AmountMinor); err != nil {
				return fmt.Errorf("economy: the plan's pot: %w", err)
			}
		}
	} else {
		status = PlanPotSettled
		if err := s.returnPlanPotTx(ctx, tx, pot); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE plan_pots SET status = $2, closed_why = $3, closed_at = now(), updated_at = now() WHERE id = $1`,
		pot.ID, status, why); err != nil {
		return fmt.Errorf("economy: the plan's pot: %w", err)
	}
	return nil
}

// returnPlanPotTx returns what the moved pot's account still holds, as closePlanPotTx says.
func (s *DualTokenStore) returnPlanPotTx(ctx context.Context, tx pgx.Tx, pot PlanPot) error {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM money_accounts WHERE id = $1 FOR UPDATE`, pot.accountID); err != nil {
		return fmt.Errorf("economy: the plan's pot: %w", err)
	}
	var left int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(balance_minor), 0)::bigint FROM money_account_balances WHERE account_id = $1 AND funding = $2`,
		pot.accountID, FundingTest).Scan(&left); err != nil {
		return fmt.Errorf("economy: the plan's pot: %w", err)
	}
	if left <= 0 {
		return nil
	}
	returns, rest, remainder, err := s.returnByShareTx(ctx, tx, pot, pot.accountID, left, func(sh PlanPotShare) int64 { return sh.AmountMinor },
		potGiveBack{kind: "plan_share_return", memo: "Not used by " + pot.Title + ", returned",
			key:           func(sh PlanPotShare, _ int64) string { return "plan_share_return:" + pot.ID + ":" + sh.userID },
			remainderKind: "plan_pot_remainder", remainderKey: "plan_pot_remainder:" + pot.ID, remainderMemo: "What is left of " + pot.Title + "'s pot after rounding"})
	if err != nil {
		return err
	}
	for _, r := range returns {
		if _, err := tx.Exec(ctx, `UPDATE plan_pot_shares SET back_entry_id = $3, back_minor = $4 WHERE pot_id = $1 AND user_id = $2`,
			pot.ID, r.share.userID, r.entryID, r.minor); err != nil {
			return fmt.Errorf("economy: the plan's pot: %w", err)
		}
	}
	if rest > 0 {
		if _, err := tx.Exec(ctx, `UPDATE plan_pots SET remainder_minor = $2, remainder_entry_id = $3 WHERE id = $1`, pot.ID, rest, remainder); err != nil {
			return fmt.Errorf("economy: the plan's pot: %w", err)
		}
	}
	return nil
}

// potGiveBack is how money a pot gives back is posted: each payer's entry's kind, memo and key, and the remainder's.
type potGiveBack struct {
	kind, memo                                 string
	key                                        func(sh PlanPotShare, back int64) string
	remainderKind, remainderKey, remainderMemo string
}

// potReturn is what one payer was given back, and its entry.
type potReturn struct {
	share   PlanPotShare
	minor   int64
	entryID string
}

// returnByShareTx pays left out of from, an account of pot's owner, to each of pot's payers in proportion to
// weight(share), rounded down, and what the rounding leaves to the owner's own account: nothing is created, and nothing
// goes to anyone who weighs nothing. It answers each return, what was left to the owner and that entry's id.
func (s *DualTokenStore) returnByShareTx(ctx context.Context, tx pgx.Tx, pot PlanPot, from string, left int64, weight func(PlanPotShare) int64,
	how potGiveBack) ([]potReturn, int64, string, error) {
	var shares int64
	for _, sh := range pot.Shares {
		if w := weight(sh); w > 0 && sh.Paid {
			shares += w
		}
	}
	var out []potReturn
	rest := left
	for _, sh := range pot.Shares {
		w := weight(sh)
		if w <= 0 || !sh.Paid {
			continue
		}
		// floor(left × weight ÷ weights), in big integers: no product overflows and nothing is rounded up.
		n := new(big.Int).Mul(big.NewInt(left), big.NewInt(w))
		back := n.Quo(n, big.NewInt(shares)).Int64()
		if back <= 0 {
			continue
		}
		key := how.key(sh, back)
		if sh.payerWS != pot.workspaceID {
			if s.screener == nil {
				return nil, 0, "", fmt.Errorf("%w: no screener is set, so no money moves to a person", partners.ErrScreeningUnavailable)
			}
			name, err := s.ownerFullName(ctx, tx, sh.payerWS)
			if err != nil {
				return nil, 0, "", err
			}
			if err := s.screener.ScreenPayment(ctx, screening.Payment{WorkspaceID: pot.workspaceID, ID: key, Capability: CapabilityCurrencyAccounts,
				Direction: "out", Counterparty: name, AmountMinor: back, Currency: pot.Currency, Funding: FundingTest}); err != nil {
				return nil, 0, "", err
			}
		}
		e, err := postMoneyTx(ctx, tx, MoneyEntry{WorkspaceID: pot.workspaceID, Capability: CapabilityCurrencyAccounts, Kind: how.kind,
			IdempotencyKey: key, Funding: FundingTest, Memo: how.memo, payeeWorkspaceID: sh.payerWS,
			Postings: []MoneyPosting{
				{AccountID: from, AmountMinor: -back, Currency: pot.Currency},
				{AccountID: sh.payerAccount, AmountMinor: back, Currency: pot.Currency}}}, noPartnerPostings)
		if errors.Is(err, ErrPayeeCannotBePaid) {
			return nil, 0, "", fmt.Errorf("%w: %s cannot be paid back just now, so nothing was returned", ErrPersonCannotBePaid, cmp.Or(sh.Name, "a payer"))
		}
		if err != nil {
			return nil, 0, "", err
		}
		out = append(out, potReturn{share: sh, minor: back, entryID: e.ID})
		rest -= back
	}
	if rest <= 0 {
		return out, 0, "", nil
	}
	// What the rounding leaves goes to the owner's own account.
	var to string
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'company' AND currency = $2
		AND status = 'open' ORDER BY created_at LIMIT 1), '')`, pot.workspaceID, pot.Currency).Scan(&to); err != nil {
		return nil, 0, "", fmt.Errorf("economy: the plan's pot: %w", err)
	}
	if to == "" { // an owner without an account in the currency: the agent's own, which is theirs
		var err error
		if to, err = openAgentAccount(ctx, tx, pot.workspaceID, pot.agentID, pot.Currency); err != nil {
			return nil, 0, "", err
		}
		if to == "" {
			return nil, 0, "", fmt.Errorf("%w: the owner has no open %s account for what is left", ErrMoneyAccountNotFound, pot.Currency)
		}
	}
	e, err := postMoneyTx(ctx, tx, MoneyEntry{WorkspaceID: pot.workspaceID, Capability: CapabilityCurrencyAccounts, Kind: how.remainderKind,
		IdempotencyKey: how.remainderKey, Funding: FundingTest, Memo: how.remainderMemo,
		Postings: []MoneyPosting{
			{AccountID: from, AmountMinor: -rest, Currency: pot.Currency},
			{AccountID: to, AmountMinor: rest, Currency: pot.Currency}}}, noPartnerPostings)
	if err != nil {
		return nil, 0, "", err
	}
	return out, rest, e.ID, nil
}

// CancelPlanPot cancels workspaceID's plan planID for its owner, and gives back everything its pot holds: every hold
// released, or what the plan's account still holds returned. Not while one of its bookings is being made.
func (s *DualTokenStore) CancelPlanPot(ctx context.Context, workspaceID, planID string) (PlanPot, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PlanPot{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := openPlan(ctx, tx, workspaceID, "", planID); err != nil {
		return PlanPot{}, err
	}
	pot, err := planPotOf(ctx, tx, workspaceID, planID, true, true)
	if err != nil {
		return PlanPot{}, err
	}
	var booking bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM service_bookings WHERE workspace_id = $1 AND plan_id = $2 AND status = $3)`,
		workspaceID, planID, BookingBooking).Scan(&booking); err != nil {
		return PlanPot{}, fmt.Errorf("economy: the plan's pot: %w", err)
	}
	if booking {
		return PlanPot{}, fmt.Errorf("%w: one of its items is being booked just now; try again in a moment", ErrPlanPotClosed)
	}
	if _, err := tx.Exec(ctx, `UPDATE plans SET status = 'cancelled', locked_at = NULL, locked_until = NULL, updated_at = now() WHERE id = $1`, planID); err != nil {
		return PlanPot{}, fmt.Errorf("economy: the plan's pot: %w", err)
	}
	if err := s.closePlanPotTx(ctx, tx, pot, PlanPotCancelled); err != nil {
		return PlanPot{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return PlanPot{}, err
	}
	return s.PlanPotOf(ctx, workspaceID, planID)
}

// settlePlanPot closes workspaceID's plan planID's live pot once the plan is booked: what it did not use given back.
func (s *DualTokenStore) settlePlanPot(ctx context.Context, workspaceID, planID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM plans WHERE id = $1 AND workspace_id = $2 FOR UPDATE`, planID, workspaceID).Scan(&status); err != nil {
		return fmt.Errorf("economy: the plan's pot: %w", err)
	}
	pot, err := planPotOf(ctx, tx, workspaceID, planID, true, true)
	if errors.Is(err, ErrPlanPotNotFound) || status != "booked" {
		return nil
	}
	if err != nil {
		return err
	}
	if err := s.closePlanPotTx(ctx, tx, pot, PlanPotBooked); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ReleaseLapsedPlanPots closes the live pots whose plan is booked or cancelled, and gives back every hold of an open
// pot whose plan was not booked by the time its prices hold. It answers how many it closed.
func (s *DualTokenStore) ReleaseLapsedPlanPots(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `SELECT p.workspace_id, p.plan_id, pl.status FROM plan_pots p JOIN plans pl ON pl.id = p.plan_id
		WHERE p.status IN ('open', 'moved') AND (pl.status IN ('booked', 'cancelled') OR (p.status = 'open' AND p.holds_until <= now()))
		ORDER BY p.holds_until LIMIT 100`)
	if err != nil {
		return 0, fmt.Errorf("economy: the plans' pots: %w", err)
	}
	type due struct{ ws, plan, status string }
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (due, error) {
		var d due
		return d, row.Scan(&d.ws, &d.plan, &d.status)
	})
	if err != nil {
		return 0, fmt.Errorf("economy: the plans' pots: %w", err)
	}
	n := 0
	for _, d := range list {
		if err := s.releaseLapsedPlanPot(ctx, d.ws, d.plan); err != nil {
			slog.Warn("economy: a plan's pot was not given back; the next run tries again", "plan_id", d.plan, "err", err)
			continue
		}
		n++
	}
	return n, nil
}

func (s *DualTokenStore) releaseLapsedPlanPot(ctx context.Context, workspaceID, planID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM plans WHERE id = $1 AND workspace_id = $2 FOR UPDATE`, planID, workspaceID).Scan(&status); err != nil {
		return fmt.Errorf("economy: the plan's pot: %w", err)
	}
	pot, err := planPotOf(ctx, tx, workspaceID, planID, true, true)
	if err != nil {
		return err
	}
	why := PlanPotLapsed
	switch {
	case status == "booked":
		why = PlanPotBooked
	case status == "cancelled":
		why = PlanPotCancelled
	case pot.Status != PlanPotOpen || pot.HoldsUntil.After(time.Now()):
		return nil // moved and still booking, or taking shares
	}
	if err := s.closePlanPotTx(ctx, tx, pot, why); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
