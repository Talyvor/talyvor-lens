package economy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/talyvor/lens/internal/partners"
)

// agent_plans.go — B69.3: PLANS AND THEIR ITEMS.
//
// An agent makes a plan for its owner (MCP plan_create) and adds to it options its own search of a service answered
// (plan_add_option, by reference): each item is copied from Lens's record of that search (service_search_options,
// written by SearchService), never from the agent's words. The owner reads every plan of every agent, shortlists or
// chooses an item, compares two, removes one and renames the plan. An agent reads only its own (plan_get).
//
// THE TOTAL. A plan's total is the sum of its chosen items' quoted prices, taxes and fees in, one per currency. It is a
// sum of whole minor units, so it is never rounded up: a displayed total rounds down. What each person would pay is
// the total divided by the plan's people, rounded up to the minor unit, so the people together always cover the total
// (by at most people-1 minor units more). An item the service gave no full price for ("Pay there") is in no total.
//
// No money moves here: booking is B69.6.

// The states of a plan's item, in the order they are shown.
const (
	PlanItemOption      = "option"
	PlanItemShortlisted = "shortlisted"
	PlanItemChosen      = "chosen"
	// PlanItemBooked is a chosen item its service booked (B69.8): it counts in the total, and no longer changes.
	PlanItemBooked = "booked"
)

// The most items one plan holds, the most plans one agent keeps, and the most people one plan is for.
const (
	PlanItemsMax  = 40
	PlansPerAgent = 200
	PlanPeopleMax = 20
	planTitleMax  = 120
)

var (
	ErrPlanNotFound = errors.New("economy: no such plan")
	// ErrPlanNotYours is an agent's key reaching another agent's plan.
	ErrPlanNotYours = errors.New("economy: that plan is another agent's")
	// ErrPlanOption is a reference the agent's own search of that service did not answer.
	ErrPlanOption = errors.New("economy: add only an option your own search of that service answered, by its reference")
	ErrPlan       = errors.New("economy: plan")
	// ErrPlanClosed is a change to a plan that is booked or cancelled.
	ErrPlanClosed = errors.New("economy: this plan is booked or cancelled, and no longer changes")
	// ErrPlanLocked is a change to the items of a plan its owner locked (B69.10).
	ErrPlanLocked = errors.New("economy: this plan is locked by its owner: its items and prices don't change until it is unlocked")
)

// PlanItem is one item of a plan, as its service quoted it when the agent's search answered it.
type PlanItem struct {
	ID               string          `json:"id"`
	Service          string          `json:"service"`
	Ref              string          `json:"ref"`
	Kind             string          `json:"kind"`
	Day              string          `json:"day,omitempty"` // YYYY-MM-DD, when it starts; "" when the service gave no date
	Title            string          `json:"title"`
	Where            string          `json:"where"`
	From             *time.Time      `json:"from,omitempty"`
	To               *time.Time      `json:"to,omitempty"`
	Price            *partners.Money `json:"price"` // null: the service gave no full price ("Pay there")
	CancellableUntil *time.Time      `json:"cancellable_until,omitempty"`
	HoldsUntil       *time.Time      `json:"holds_until,omitempty"`
	PictureURL       string          `json:"picture_url,omitempty"`
	Source           string          `json:"source"`
	Test             bool            `json:"test"`
	State            string          `json:"state"` // option | shortlisted | chosen | booked
	AddedAt          time.Time       `json:"added_at"`
}

// PlanTotal is a plan's chosen items in one currency: their total, what each person would pay (rounded up), and how
// many items it counts.
type PlanTotal struct {
	Currency        string `json:"currency"`
	TotalMinor      int64  `json:"total_minor"`
	EachPersonMinor int64  `json:"each_person_minor"`
	Items           int    `json:"items"`
}

// Plan is a plan with its items, oldest day first, and the totals of its chosen items.
type Plan struct {
	ID        string      `json:"id"`
	AgentID   string      `json:"agent_id"`
	Title     string      `json:"title"`
	People    int         `json:"people"`
	Status    string      `json:"status"` // draft | shared | booked | cancelled
	CreatedAt time.Time   `json:"created_at"`
	UpdatedAt time.Time   `json:"updated_at"`
	Locked    *PlanLock   `json:"locked"` // B69.10: null unless its owner locked it and its prices still hold
	Days      []string    `json:"days"`
	Items     []PlanItem  `json:"items"`
	Totals    []PlanTotal `json:"totals"`

	lockedAt, lockedUntil *time.Time
}

// PlanLock is a plan its owner locked (B69.10): when, and until when its items and prices stay as they are, the
// earliest time one of its chosen prices holds until.
type PlanLock struct {
	At    time.Time `json:"at"`
	Until time.Time `json:"until"`
}

// PlanComparison is two items of one plan side by side. Cheaper is "a" or "b" when both are priced in one currency
// and differ, else ""; DifferenceMinor is b's price less a's then.
type PlanComparison struct {
	PlanID          string   `json:"plan_id"`
	A               PlanItem `json:"a"`
	B               PlanItem `json:"b"`
	Cheaper         string   `json:"cheaper"`
	DifferenceMinor *int64   `json:"difference_minor"`
}

// EachPerson is what each of people would pay of totalMinor: rounded up, so together they cover it.
func EachPerson(totalMinor int64, people int) int64 {
	if people < 1 {
		people = 1
	}
	n := int64(people)
	return (totalMinor + n - 1) / n
}

// finish fills p's days and totals from its items.
func (p *Plan) finish() {
	if p.lockedAt != nil && p.lockedUntil != nil {
		p.Locked = &PlanLock{At: *p.lockedAt, Until: *p.lockedUntil}
	}
	if p.Items == nil {
		p.Items = []PlanItem{}
	}
	slices.SortStableFunc(p.Items, func(a, b PlanItem) int {
		if c := strings.Compare(a.Day, b.Day); c != 0 {
			return c
		}
		if a.From != nil && b.From != nil {
			if c := a.From.Compare(*b.From); c != 0 {
				return c
			}
		}
		return strings.Compare(a.AddedAt.Format(time.RFC3339Nano)+a.ID, b.AddedAt.Format(time.RFC3339Nano)+b.ID)
	})
	p.Days, p.Totals = []string{}, []PlanTotal{}
	at := map[string]int{}
	for _, it := range p.Items {
		if it.Day != "" && (len(p.Days) == 0 || p.Days[len(p.Days)-1] != it.Day) {
			p.Days = append(p.Days, it.Day)
		}
		if (it.State != PlanItemChosen && it.State != PlanItemBooked) || it.Price == nil {
			continue
		}
		i, ok := at[it.Price.Currency]
		if !ok {
			i = len(p.Totals)
			at[it.Price.Currency] = i
			p.Totals = append(p.Totals, PlanTotal{Currency: it.Price.Currency})
		}
		p.Totals[i].TotalMinor += it.Price.Minor
		p.Totals[i].Items++
	}
	for i := range p.Totals {
		p.Totals[i].EachPersonMinor = EachPerson(p.Totals[i].TotalMinor, p.People)
	}
}

// recordSearchOptions keeps what agentID's search of providerID answered, so it can add one to a plan by reference.
func (s *DualTokenStore) recordSearchOptions(ctx context.Context, workspaceID, agentID, providerID string, opts []partners.ServiceOption) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, o := range opts {
		if o.Ref == "" {
			continue
		}
		raw, err := json.Marshal(o)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO service_search_options (workspace_id, agent_id, provider_id, ref, option) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (workspace_id, agent_id, provider_id, ref) DO UPDATE SET option = EXCLUDED.option, searched_at = now()`,
			workspaceID, agentID, providerID, o.Ref, string(raw)); err != nil {
			return fmt.Errorf("economy: keep the search's options: %w", err)
		}
	}
	// B69.10: a locked plan's chosen price quoted differently ends its lock.
	if err := unlockOnNewPrices(ctx, tx, workspaceID, agentID, providerID, opts); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// CreatePlan makes a plan for agentID: a title, and the people it is for (1 when 0).
func (s *DualTokenStore) CreatePlan(ctx context.Context, workspaceID, agentID, title string, people int) (Plan, error) {
	var p Plan
	title = partners.CleanOutsideText(title, planTitleMax)
	if title == "" {
		return p, fmt.Errorf("%w: a plan needs a title", ErrPlan)
	}
	if people == 0 {
		people = 1
	}
	if people < 1 || people > PlanPeopleMax {
		return p, fmt.Errorf("%w: a plan is for 1 to %d people", ErrPlan, PlanPeopleMax)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return p, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockAgent(ctx, tx, workspaceID, agentID); err != nil {
		return p, err
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM plans WHERE workspace_id = $1 AND agent_id = $2`, workspaceID, agentID).Scan(&n); err != nil {
		return p, fmt.Errorf("economy: plans: %w", err)
	}
	if n >= PlansPerAgent {
		return p, fmt.Errorf("%w: an agent keeps at most %d plans", ErrPlan, PlansPerAgent)
	}
	id := "pln_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	err = tx.QueryRow(ctx, `INSERT INTO plans (id, workspace_id, agent_id, title, people) VALUES ($1, $2, $3, $4, $5)
		RETURNING `+planColumns, id, workspaceID, agentID, title, people).Scan(planDest(&p)...)
	if err != nil {
		return p, fmt.Errorf("economy: create plan: %w", err)
	}
	p.finish()
	return p, tx.Commit(ctx)
}

// planColumns reads a plan; its lock only while it holds (B69.10).
const planColumns = `id, agent_id, title, people, status, created_at, updated_at,
	CASE WHEN locked_until > now() THEN locked_at END, CASE WHEN locked_until > now() THEN locked_until END`

func planDest(p *Plan) []any {
	return []any{&p.ID, &p.AgentID, &p.Title, &p.People, &p.Status, &p.CreatedAt, &p.UpdatedAt, &p.lockedAt, &p.lockedUntil}
}

const planItemColumns = `id, plan_id, provider_id, ref, kind, COALESCE(to_char(day, 'YYYY-MM-DD'), ''), title, place, starts_at, ends_at,
	price_minor, currency, cancellable_until, holds_until, picture_url, source, test, state, created_at`

func scanPlanItem(row pgx.Row) (planID string, it PlanItem, err error) {
	var id int64
	var minor *int64
	var currency *string
	err = row.Scan(&id, &planID, &it.Service, &it.Ref, &it.Kind, &it.Day, &it.Title, &it.Where, &it.From, &it.To, &minor, &currency,
		&it.CancellableUntil, &it.HoldsUntil, &it.PictureURL, &it.Source, &it.Test, &it.State, &it.AddedAt)
	it.ID = strconv.FormatInt(id, 10)
	if minor != nil && currency != nil {
		it.Price = &partners.Money{Minor: *minor, Currency: *currency}
	}
	return planID, it, err
}

type pgxQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

// withItems fills each plan of plans with its items, days and totals.
func withItems(ctx context.Context, q pgxQuerier, workspaceID string, plans []Plan) ([]Plan, error) {
	if len(plans) == 0 {
		return plans, nil
	}
	ids := make([]string, len(plans))
	at := make(map[string]int, len(plans))
	for i, p := range plans {
		ids[i], at[p.ID] = p.ID, i
	}
	rows, err := q.Query(ctx, `SELECT `+planItemColumns+` FROM plan_items WHERE workspace_id = $1 AND plan_id = ANY($2) ORDER BY id`, workspaceID, ids)
	if err != nil {
		return nil, fmt.Errorf("economy: plan items: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		planID, it, err := scanPlanItem(rows)
		if err != nil {
			return nil, fmt.Errorf("economy: plan items: %w", err)
		}
		plans[at[planID]].Items = append(plans[at[planID]].Items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range plans {
		plans[i].finish()
	}
	return plans, nil
}

// Plans reads workspaceID's plans, newest first, with their items: every agent's when agentID is "", else that agent's.
func (s *DualTokenStore) Plans(ctx context.Context, workspaceID, agentID string) ([]Plan, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+planColumns+` FROM plans WHERE workspace_id = $1 AND ($2 = '' OR agent_id = $2)
		ORDER BY created_at DESC, id DESC LIMIT 500`, workspaceID, agentID)
	if err != nil {
		return nil, fmt.Errorf("economy: plans: %w", err)
	}
	plans, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Plan, error) {
		var p Plan
		return p, row.Scan(planDest(&p)...)
	})
	if err != nil {
		return nil, fmt.Errorf("economy: plans: %w", err)
	}
	if plans == nil {
		plans = []Plan{}
	}
	return withItems(ctx, s.pool, workspaceID, plans)
}

// GetPlan reads planID of workspaceID with its items; ErrPlanNotFound when it is not there or another workspace's.
func (s *DualTokenStore) GetPlan(ctx context.Context, workspaceID, planID string) (Plan, error) {
	return getPlan(ctx, s.pool, workspaceID, planID, false)
}

func getPlan(ctx context.Context, q pgxQuerier, workspaceID, planID string, lock bool) (Plan, error) {
	var p Plan
	var err error
	if lock {
		err = q.QueryRow(ctx, `SELECT `+planColumns+` FROM plans WHERE id = $1 AND workspace_id = $2 FOR UPDATE`, planID, workspaceID).Scan(planDest(&p)...)
	} else {
		err = q.QueryRow(ctx, `SELECT `+planColumns+` FROM plans WHERE id = $1 AND workspace_id = $2`, planID, workspaceID).Scan(planDest(&p)...)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrPlanNotFound
	}
	if err != nil {
		return p, fmt.Errorf("economy: plan: %w", err)
	}
	out, err := withItems(ctx, q, workspaceID, []Plan{p})
	if err != nil {
		return p, err
	}
	return out[0], nil
}

// openPlan locks planID for a change: ErrPlanNotFound, ErrPlanNotYours when agentID is not "" and not its agent, or
// ErrPlanClosed once it is booked or cancelled.
func openPlan(ctx context.Context, tx pgx.Tx, workspaceID, agentID, planID string) (Plan, error) {
	p, err := getPlan(ctx, tx, workspaceID, planID, true)
	if err != nil {
		return p, err
	}
	if agentID != "" && p.AgentID != agentID {
		return p, ErrPlanNotYours
	}
	if p.Status == "booked" || p.Status == "cancelled" {
		return p, ErrPlanClosed
	}
	return p, nil
}

// AddPlanOption adds to agentID's plan planID the option its own search of providerID answered as ref, as an option
// or, when state is "chosen", chosen. The same reference added again answers the item already there.
func (s *DualTokenStore) AddPlanOption(ctx context.Context, workspaceID, agentID, planID, providerID, ref, state string) (Plan, PlanItem, error) {
	var it PlanItem
	switch state {
	case "":
		state = PlanItemOption
	case PlanItemOption, PlanItemChosen:
	default:
		return Plan{}, it, fmt.Errorf("%w: an agent adds an item as an option or chosen", ErrPlan)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Plan{}, it, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := openPlan(ctx, tx, workspaceID, agentID, planID)
	if err != nil {
		return p, it, err
	}
	if p.Locked != nil {
		return p, it, ErrPlanLocked
	}
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT option FROM service_search_options WHERE workspace_id = $1 AND agent_id = $2 AND provider_id = $3 AND ref = $4`,
		workspaceID, agentID, providerID, ref).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, it, ErrPlanOption
	}
	if err != nil {
		return p, it, fmt.Errorf("economy: the search's option: %w", err)
	}
	var o partners.ServiceOption
	if err := json.Unmarshal(raw, &o); err != nil {
		return p, it, fmt.Errorf("economy: the search's option: %w", err)
	}
	for _, have := range p.Items {
		if have.Service == providerID && have.Ref == ref {
			return p, have, tx.Commit(ctx)
		}
	}
	if len(p.Items) >= PlanItemsMax {
		return p, it, fmt.Errorf("%w: a plan holds at most %d items", ErrPlan, PlanItemsMax)
	}
	var day *time.Time
	if o.From != nil {
		d := o.From.UTC().Truncate(24 * time.Hour)
		day = &d
	}
	var minor *int64
	var currency *string
	if o.Price != nil {
		minor, currency = &o.Price.Minor, &o.Price.Currency
	}
	_, it, err = scanPlanItem(tx.QueryRow(ctx, `INSERT INTO plan_items (plan_id, workspace_id, provider_id, ref, kind, day, title, place,
			starts_at, ends_at, price_minor, currency, cancellable_until, holds_until, picture_url, source, test, state)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)
		RETURNING `+planItemColumns,
		planID, workspaceID, providerID, ref, o.Kind, day, o.Title, o.Where, o.From, o.To, minor, currency, o.CancellableUntil,
		o.PriceHoldsUntil, o.PictureURL, o.Source, o.Test, state))
	if err != nil {
		return p, it, fmt.Errorf("economy: add to plan: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE plans SET updated_at = now() WHERE id = $1`, planID); err != nil {
		return p, it, fmt.Errorf("economy: add to plan: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return p, it, err
	}
	p, err = s.GetPlan(ctx, workspaceID, planID)
	return p, it, err
}

// RenamePlan gives planID a new title.
func (s *DualTokenStore) RenamePlan(ctx context.Context, workspaceID, planID, title string) (Plan, error) {
	title = partners.CleanOutsideText(title, planTitleMax)
	if title == "" {
		return Plan{}, fmt.Errorf("%w: a plan needs a title", ErrPlan)
	}
	tag, err := s.pool.Exec(ctx, `UPDATE plans SET title = $3, updated_at = now() WHERE id = $1 AND workspace_id = $2`, planID, workspaceID, title)
	if err != nil {
		return Plan{}, fmt.Errorf("economy: rename plan: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return Plan{}, ErrPlanNotFound
	}
	return s.GetPlan(ctx, workspaceID, planID)
}

// SetPlanItemState makes itemID of planID an option, shortlisted or chosen.
func (s *DualTokenStore) SetPlanItemState(ctx context.Context, workspaceID, planID, itemID, state string) (Plan, error) {
	if state != PlanItemOption && state != PlanItemShortlisted && state != PlanItemChosen {
		return Plan{}, fmt.Errorf("%w: an item is an option, shortlisted or chosen", ErrPlan)
	}
	return s.changePlanItem(ctx, workspaceID, planID, itemID, func(tx pgx.Tx, id int64) (pgconn.CommandTag, error) {
		return tx.Exec(ctx, `UPDATE plan_items SET state = $4 WHERE id = $1 AND plan_id = $2 AND workspace_id = $3`, id, planID, workspaceID, state)
	})
}

// RemovePlanItem takes itemID out of planID.
func (s *DualTokenStore) RemovePlanItem(ctx context.Context, workspaceID, planID, itemID string) (Plan, error) {
	return s.changePlanItem(ctx, workspaceID, planID, itemID, func(tx pgx.Tx, id int64) (pgconn.CommandTag, error) {
		return tx.Exec(ctx, `DELETE FROM plan_items WHERE id = $1 AND plan_id = $2 AND workspace_id = $3`, id, planID, workspaceID)
	})
}

// changePlanItem applies change to item itemID of planID, inside the plan's lock, once the plan still changes.
func (s *DualTokenStore) changePlanItem(ctx context.Context, workspaceID, planID, itemID string, change func(pgx.Tx, int64) (pgconn.CommandTag, error)) (Plan, error) {
	id, err := strconv.ParseInt(itemID, 10, 64)
	if err != nil {
		return Plan{}, ErrPlanNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Plan{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if p, err := openPlan(ctx, tx, workspaceID, "", planID); err != nil {
		return Plan{}, err
	} else if p.Locked != nil {
		return Plan{}, ErrPlanLocked
	}
	var state string
	if err := tx.QueryRow(ctx, `SELECT state FROM plan_items WHERE id = $1 AND plan_id = $2 AND workspace_id = $3`, id, planID, workspaceID).
		Scan(&state); err == nil && state == PlanItemBooked {
		return Plan{}, fmt.Errorf("%w: a booked item no longer changes", ErrPlan)
	}
	tag, err := change(tx, id)
	if err != nil {
		return Plan{}, fmt.Errorf("economy: plan item: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return Plan{}, ErrPlanNotFound
	}
	if _, err := tx.Exec(ctx, `UPDATE plans SET updated_at = now() WHERE id = $1`, planID); err != nil {
		return Plan{}, fmt.Errorf("economy: plan item: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Plan{}, err
	}
	return s.GetPlan(ctx, workspaceID, planID)
}

// ComparePlanItems sets items a and b of planID side by side.
func (s *DualTokenStore) ComparePlanItems(ctx context.Context, workspaceID, planID, a, b string) (PlanComparison, error) {
	out := PlanComparison{PlanID: planID}
	p, err := s.GetPlan(ctx, workspaceID, planID)
	if err != nil {
		return out, err
	}
	var okA, okB bool
	for _, it := range p.Items {
		switch it.ID {
		case a:
			out.A, okA = it, true
		case b:
			out.B, okB = it, true
		}
	}
	if !okA || !okB || a == b {
		return out, fmt.Errorf("%w: compare two different items of this plan", ErrPlan)
	}
	if out.A.Price != nil && out.B.Price != nil && out.A.Price.Currency == out.B.Price.Currency {
		d := out.B.Price.Minor - out.A.Price.Minor
		out.DifferenceMinor = &d
		switch {
		case d > 0:
			out.Cheaper = "a"
		case d < 0:
			out.Cheaper = "b"
		}
	}
	return out, nil
}
