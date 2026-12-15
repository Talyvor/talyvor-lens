package economy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/partners"
)

// plan_groups.go — B69.10: A PLAN IN A GROUP, SHOWN TO ITS MEMBERS, LOCKED BY THE OWNER.
//
// The agent's owner, or the agent with its own key (MCP plan_share_to_group), shares one of the agent's plans into an
// encrypted group the owner and the agent are both live members of. The plan stays the owner's: the group's members
// read it through Lens (GroupPlans) while its owner is still in the group, and read only GroupPlan's fields: the items,
// their prices with taxes and fees, until when each can be cancelled and how long its price holds, the service each
// comes from, the total and the price for each person. Never a service's reference, a booking's code, a traveller, a
// payment or anyone's balance. Polls and votes are the agent's own messages in the encrypted group: Lens never counts
// them.
//
// THE LOCK. Only the owner locks a plan (LockPlan) and unlocks it. Locked, its items and prices don't change
// (ErrPlanLocked) until the earliest time one of its chosen prices holds until; then the lock simply ends. A chosen
// item's price that its service quotes differently while it is locked (a search that answers the same reference at
// another price) ends the lock at once, with a line to every group the plan is in naming the item, what it was and
// what it is now. Sharing, locking and unlocking are each a line in the group (chat_group_events, subject the plan's
// agent), drawn by the apps as a centred line. No money moves here, and logs count only.

// ErrPlanNotInGroup is a plan that is not shared into a chat the caller is a live member of; or a plan the owner
// unshares that was not shared there.
var ErrPlanNotInGroup = errors.New("economy: no such plan in that chat")

// The lines a plan makes in a group.
const (
	planLineShared   = "plan_shared"
	planLineUnshared = "plan_unshared"
	planLineLocked   = "plan_locked"
	planLineUnlocked = "plan_unlocked"

	// PlanUnlockedByOwner and PlanUnlockedPriceChanged are why a plan was unlocked.
	PlanUnlockedByOwner      = "owner"
	PlanUnlockedPriceChanged = "price_changed"
)

// PlanGroupShare is a group a plan is shared into, as its owner reads it.
type PlanGroupShare struct {
	PlanID   string    `json:"plan_id"`
	GroupID  string    `json:"group_id"` // base64url
	SharedAt time.Time `json:"shared_at"`
}

// ChatGroupPlanLine is what a plan's line in a group says: the plan, and for a lock until when, for an unlock why, and
// for a changed price the item, its price as it was and as it is now. B69.12: for a refund (plan_refund, its subject
// the person it went back to) the item, the refund, and what went back to them.
type ChatGroupPlanLine struct {
	ID       string          `json:"id"`
	Title    string          `json:"title"`
	Until    *time.Time      `json:"until,omitempty"`
	Why      string          `json:"why,omitempty"`
	Item     string          `json:"item,omitempty"`
	Was      *partners.Money `json:"was,omitempty"`
	Now      *partners.Money `json:"now,omitempty"`
	RefundID string          `json:"refund_id,omitempty"`
	Refund   *partners.Money `json:"refund,omitempty"`
	Back     *partners.Money `json:"back,omitempty"`
}

// GroupPlanItem is one item of a plan as a group's members read it.
type GroupPlanItem struct {
	ID               string          `json:"id"`
	Day              string          `json:"day,omitempty"`
	Kind             string          `json:"kind"`
	Title            string          `json:"title"`
	Where            string          `json:"where"`
	From             *time.Time      `json:"from,omitempty"`
	To               *time.Time      `json:"to,omitempty"`
	Service          string          `json:"service"` // the service's name
	Price            *partners.Money `json:"price"`   // with taxes and fees; null: the service gave no full price
	CancellableUntil *time.Time      `json:"cancellable_until,omitempty"`
	HoldsUntil       *time.Time      `json:"holds_until,omitempty"`
	PictureURL       string          `json:"picture_url,omitempty"`
	State            string          `json:"state"` // option | shortlisted | chosen | booked
}

// GroupPlanAgent is whose plan it is: the agent's name and its owner's chat profile.
type GroupPlanAgent struct {
	Name      string  `json:"name"`
	Owner     *string `json:"owner"`      // the owner's chat profile's id
	OwnerName string  `json:"owner_name"` // the name the owner shows in chat
}

// GroupPlan is a plan shared into a group, as its members read it.
type GroupPlan struct {
	ID        string            `json:"id"`
	Title     string            `json:"title"`
	People    int               `json:"people"`
	Status    string            `json:"status"` // not_booked | booked | cancelled
	Agent     GroupPlanAgent    `json:"agent"`
	Locked    *PlanLock         `json:"locked"`
	Days      []string          `json:"days"`
	Items     []GroupPlanItem   `json:"items"`
	Totals    []PublicPlanTotal `json:"totals"`
	SharedAt  time.Time         `json:"shared_at"`
	UpdatedAt time.Time         `json:"updated_at"`
}

// planGroupLine adds a line of kind about plan p to each group it is shared into (only groupID when not nil), at each
// group's last message, by actor (nil: Lens).
func planGroupLine(ctx context.Context, tx pgx.Tx, p Plan, groupID []byte, kind string, actor *string, line ChatGroupPlanLine) error {
	line.ID, line.Title = p.ID, p.Title
	detail, err := json.Marshal(line)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO chat_group_events (group_id, seq, kind, actor_id, subject_id, plan_id, detail)
		SELECT s.group_id, g.last_seq, $2, $3, $4, $1, $5 FROM plan_group_shares s JOIN chat_groups g ON g.group_id = s.group_id
		WHERE s.plan_id = $1 AND ($6::bytea IS NULL OR s.group_id = $6)`,
		p.ID, kind, actor, chatAgentPerson+p.AgentID, string(detail), groupID); err != nil {
		return fmt.Errorf("economy: plan groups: %w", err)
	}
	return nil
}

// SharePlanToGroup shares planID of workspaceID into groupID, by sharedBy (the owner's user id, or the agent's
// "agent:<id>"). agentID is the agent whose own key asks (its own plans only, else ErrPlanNotYours); "" for the owner.
// The plan's agent must be a live member of the group (ErrChatNotMember otherwise), and so must its owner. Sharing it
// again changes nothing.
func (s *DualTokenStore) SharePlanToGroup(ctx context.Context, workspaceID, agentID, planID string, groupID []byte, sharedBy string) (PlanGroupShare, error) {
	out := PlanGroupShare{PlanID: planID, GroupID: b64url.EncodeToString(groupID)}
	p, err := s.GetPlan(ctx, workspaceID, planID)
	if err != nil {
		return out, err
	}
	if agentID != "" && p.AgentID != agentID {
		return out, ErrPlanNotYours
	}
	if _, err := s.chatAgentInGroup(ctx, workspaceID, p.AgentID, groupID); err != nil {
		return out, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if p, err = getPlan(ctx, tx, workspaceID, planID, true); err != nil {
		return out, err
	}
	var owner string
	if err := tx.QueryRow(ctx, `SELECT owner_user_id FROM agent_accounts WHERE id = $1 AND workspace_id = $2`, p.AgentID, workspaceID).Scan(&owner); err != nil {
		return out, fmt.Errorf("economy: plan groups: %w", err)
	}
	if role, err := chatGroupRole(ctx, tx, groupID, owner); err != nil {
		return out, err
	} else if owner == "" || role == "" {
		return out, ErrChatNotMember
	}
	err = tx.QueryRow(ctx, `INSERT INTO plan_group_shares (plan_id, group_id, workspace_id, shared_by) VALUES ($1, $2, $3, $4)
		ON CONFLICT (plan_id, group_id) DO NOTHING RETURNING created_at`, planID, groupID, workspaceID, sharedBy).Scan(&out.SharedAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if err := tx.QueryRow(ctx, `SELECT created_at FROM plan_group_shares WHERE plan_id = $1 AND group_id = $2`, planID, groupID).Scan(&out.SharedAt); err != nil {
			return out, fmt.Errorf("economy: plan groups: %w", err)
		}
		return out, tx.Commit(ctx)
	case err != nil:
		return out, fmt.Errorf("economy: plan groups: %w", err)
	}
	if err := planGroupLine(ctx, tx, p, groupID, planLineShared, &sharedBy, ChatGroupPlanLine{}); err != nil {
		return out, err
	}
	return out, tx.Commit(ctx)
}

// UnsharePlanFromGroup takes planID of workspaceID out of groupID, by the owner's user id by: ErrPlanNotInGroup when
// it was not there.
func (s *DualTokenStore) UnsharePlanFromGroup(ctx context.Context, workspaceID, planID string, groupID []byte, by string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := getPlan(ctx, tx, workspaceID, planID, true)
	if err != nil {
		return err
	}
	if err := planGroupLine(ctx, tx, p, groupID, planLineUnshared, &by, ChatGroupPlanLine{}); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM plan_group_shares WHERE plan_id = $1 AND group_id = $2 AND workspace_id = $3`, planID, groupID, workspaceID)
	if err != nil {
		return fmt.Errorf("economy: plan groups: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrPlanNotInGroup
	}
	return tx.Commit(ctx)
}

// PlanGroups are the groups planID of workspaceID is shared into, newest first.
func (s *DualTokenStore) PlanGroups(ctx context.Context, workspaceID, planID string) ([]PlanGroupShare, error) {
	if _, err := s.GetPlan(ctx, workspaceID, planID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT plan_id, group_id, created_at FROM plan_group_shares WHERE plan_id = $1 AND workspace_id = $2
		ORDER BY created_at DESC, group_id`, planID, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("economy: plan groups: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (PlanGroupShare, error) {
		var g PlanGroupShare
		var id []byte
		err := row.Scan(&g.PlanID, &id, &g.SharedAt)
		g.GroupID = b64url.EncodeToString(id)
		return g, err
	})
	if err != nil {
		return nil, fmt.Errorf("economy: plan groups: %w", err)
	}
	if out == nil {
		out = []PlanGroupShare{}
	}
	return out, nil
}

// LockPlan locks planID of workspaceID, by the owner's user id by: its items and prices stay as they are until the
// earliest time one of its chosen prices holds until. A plan with no chosen price, or whose chosen prices no service
// holds, or no longer holds, is ErrPlan; a booked or cancelled one ErrPlanClosed. Locking it again sets it afresh.
func (s *DualTokenStore) LockPlan(ctx context.Context, workspaceID, planID, by string) (Plan, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Plan{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := openPlan(ctx, tx, workspaceID, "", planID)
	if err != nil {
		return p, err
	}
	var until *time.Time
	priced := false
	for _, it := range p.Items {
		if it.State != PlanItemChosen || it.Price == nil {
			continue
		}
		priced = true
		if it.HoldsUntil != nil && (until == nil || it.HoldsUntil.Before(*until)) {
			until = it.HoldsUntil
		}
	}
	switch {
	case !priced:
		return p, fmt.Errorf("%w: choose an item with a price before locking the plan", ErrPlan)
	case until == nil:
		return p, fmt.Errorf("%w: no chosen price in this plan is held by its service, so there is nothing to lock", ErrPlan)
	case !until.After(time.Now()):
		return p, fmt.Errorf("%w: a chosen price no longer holds: ask the agent to search again", ErrPlan)
	}
	if _, err := tx.Exec(ctx, `UPDATE plans SET locked_at = now(), locked_until = $2, updated_at = now() WHERE id = $1`, planID, *until); err != nil {
		return p, fmt.Errorf("economy: lock plan: %w", err)
	}
	if err := planGroupLine(ctx, tx, p, nil, planLineLocked, &by, ChatGroupPlanLine{Until: until}); err != nil {
		return p, err
	}
	if err := tx.Commit(ctx); err != nil {
		return p, err
	}
	return s.GetPlan(ctx, workspaceID, planID)
}

// UnlockPlan unlocks planID of workspaceID, by the owner's user id by. A plan that is not locked stays as it is.
func (s *DualTokenStore) UnlockPlan(ctx context.Context, workspaceID, planID, by string) (Plan, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Plan{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := getPlan(ctx, tx, workspaceID, planID, true)
	if err != nil || p.Locked == nil {
		return p, err
	}
	if err := unlockPlan(ctx, tx, p, &by, ChatGroupPlanLine{Why: PlanUnlockedByOwner}); err != nil {
		return p, err
	}
	if err := tx.Commit(ctx); err != nil {
		return p, err
	}
	return s.GetPlan(ctx, workspaceID, planID)
}

func unlockPlan(ctx context.Context, tx pgx.Tx, p Plan, actor *string, line ChatGroupPlanLine) error {
	if _, err := tx.Exec(ctx, `UPDATE plans SET locked_at = NULL, locked_until = NULL, updated_at = now() WHERE id = $1`, p.ID); err != nil {
		return fmt.Errorf("economy: unlock plan: %w", err)
	}
	return planGroupLine(ctx, tx, p, nil, planLineUnlocked, actor, line)
}

// unlockOnNewPrices ends, inside tx, the lock of every locked plan of agentID with a chosen item of providerID whose
// service, searched by that agent, now quotes its reference at another price in the same currency, or at none: one
// line each. Only the agent's own searches touch its plans, as only they fill them.
func unlockOnNewPrices(ctx context.Context, tx pgx.Tx, workspaceID, agentID, providerID string, opts []partners.ServiceOption) error {
	quoted := make(map[string]*partners.Money, len(opts))
	refs := make([]string, 0, len(opts))
	for _, o := range opts {
		if o.Ref != "" {
			quoted[o.Ref] = o.Price
			refs = append(refs, o.Ref)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	type held struct {
		plan      Plan
		item, ref string
		minor     int64
		currency  string
	}
	rows, err := tx.Query(ctx, `SELECT p.id, p.agent_id, p.title, pi.title, pi.ref, pi.price_minor, pi.currency
		FROM plan_items pi JOIN plans p ON p.id = pi.plan_id
		WHERE pi.workspace_id = $1 AND p.agent_id = $4 AND pi.provider_id = $2 AND pi.ref = ANY($3) AND pi.state = 'chosen'
		  AND pi.price_minor IS NOT NULL AND p.locked_until > now()
		ORDER BY p.id, pi.id FOR UPDATE OF p`, workspaceID, providerID, refs, agentID)
	if err != nil {
		return fmt.Errorf("economy: plan locks: %w", err)
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (held, error) {
		var h held
		return h, row.Scan(&h.plan.ID, &h.plan.AgentID, &h.plan.Title, &h.item, &h.ref, &h.minor, &h.currency)
	})
	if err != nil {
		return fmt.Errorf("economy: plan locks: %w", err)
	}
	unlocked := map[string]bool{}
	for _, h := range items {
		now := quoted[h.ref]
		if unlocked[h.plan.ID] || (now != nil && (now.Currency != h.currency || now.Minor == h.minor)) {
			continue
		}
		unlocked[h.plan.ID] = true
		was := &partners.Money{Minor: h.minor, Currency: h.currency}
		if err := unlockPlan(ctx, tx, h.plan, nil, ChatGroupPlanLine{Why: PlanUnlockedPriceChanged, Item: h.item, Was: was, Now: now}); err != nil {
			return err
		}
	}
	return nil
}

// GroupPlans hands userID's device deviceID, a live member of groupID, the plans shared into it whose owner is still
// in it, newest first: only planID's when it is not "" (ErrPlanNotInGroup when it is not there). A device that is not
// a live member reads ErrPlanNotInGroup too.
func (s *DualTokenStore) GroupPlans(ctx context.Context, userID, deviceID string, groupID []byte, planID string) ([]GroupPlan, error) {
	tx, _, _, _, err := s.liveChatGroupMember(ctx, userID, deviceID, groupID, false)
	if errors.Is(err, ErrChatNotMember) {
		return nil, ErrPlanNotInGroup
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	type shared struct {
		planID, workspaceID string
		at                  time.Time
		agent               GroupPlanAgent
		ownerName           *string
	}
	rows, err := tx.Query(ctx, `SELECT s.plan_id, s.workspace_id, s.created_at, a.name, op.id, op.name
		FROM plan_group_shares s JOIN plans p ON p.id = s.plan_id
		JOIN agent_accounts a ON a.id = p.agent_id AND a.workspace_id = p.workspace_id
		LEFT JOIN chat_profiles op ON op.user_id = a.owner_user_id
		WHERE s.group_id = $1 AND ($2 = '' OR s.plan_id = $2)
		  AND EXISTS (SELECT 1 FROM chat_group_roles r WHERE r.group_id = s.group_id AND r.user_id = a.owner_user_id)
		ORDER BY s.created_at DESC, s.plan_id LIMIT 100`, groupID, planID)
	if err != nil {
		return nil, fmt.Errorf("economy: plan groups: %w", err)
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (shared, error) {
		var sh shared
		return sh, row.Scan(&sh.planID, &sh.workspaceID, &sh.at, &sh.agent.Name, &sh.agent.Owner, &sh.ownerName)
	})
	if err != nil {
		return nil, fmt.Errorf("economy: plan groups: %w", err)
	}
	if planID != "" && len(list) == 0 {
		return nil, ErrPlanNotInGroup
	}
	services := map[string]string{}
	srows, err := tx.Query(ctx, `SELECT id, name FROM service_providers`)
	if err != nil {
		return nil, fmt.Errorf("economy: plan groups: %w", err)
	}
	for srows.Next() {
		var id, name string
		if err := srows.Scan(&id, &name); err != nil {
			srows.Close()
			return nil, err
		}
		services[id] = name
	}
	srows.Close()
	out := make([]GroupPlan, 0, len(list))
	for _, sh := range list {
		p, err := getPlan(ctx, tx, sh.workspaceID, sh.planID, false)
		if err != nil {
			return nil, err
		}
		g := GroupPlan{ID: p.ID, Title: p.Title, People: p.People, Status: PublicPlanNotBooked, Agent: sh.agent, Locked: p.Locked,
			Days: p.Days, Items: make([]GroupPlanItem, 0, len(p.Items)), Totals: []PublicPlanTotal{}, SharedAt: sh.at, UpdatedAt: p.UpdatedAt}
		if sh.ownerName != nil {
			g.Agent.OwnerName = *sh.ownerName
		}
		switch p.Status {
		case "booked":
			g.Status = PublicPlanBooked
		case "cancelled":
			g.Status = PublicPlanCancelled
		}
		for _, it := range p.Items {
			g.Items = append(g.Items, GroupPlanItem{ID: it.ID, Day: it.Day, Kind: it.Kind, Title: it.Title, Where: it.Where, From: it.From, To: it.To,
				Service: services[it.Service], Price: it.Price, CancellableUntil: it.CancellableUntil, HoldsUntil: it.HoldsUntil,
				PictureURL: it.PictureURL, State: it.State})
		}
		for _, t := range p.Totals {
			g.Totals = append(g.Totals, PublicPlanTotal{Currency: t.Currency, TotalMinor: t.TotalMinor, EachPersonMinor: t.EachPersonMinor})
		}
		out = append(out, g)
	}
	return out, nil
}
