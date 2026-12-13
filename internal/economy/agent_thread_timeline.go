package economy

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// agent_thread_timeline.go — B68.4: AN AGENT'S THREAD AS ONE TIMELINE.
//
// The thread the apps draw (CHAT-DESIGN.md section 3) is the agent's messages (B68.2) with its money between them: each
// approval it asked for, as a request while it waits and as a decision once it is decided or has run out, and each
// payment it made, as a receipt. Every money item is read from Lens's own records — agent_approvals, payment_proofs (one
// row per payment the rules let through, in the payment's own transaction) and the charges on its single-use cards
// (money_card_authorizations, which no rules judge: their batch was approved) — never from anything the agent wrote.
// What the agent said a payment is for (its task, B62.2) comes just before its card as an agent message, in its own
// words; a receipt for an approved payment does not repeat the words its request already showed. A decision's note is
// not in it. This reads and moves nothing.
//
// Each item keeps the place it was made at: a request that is decided stays where it was asked, as the design keeps
// the card. A page is the newest limit items before its cursor, oldest first; next_cursor fetches the page before it.

// Kinds of item in a thread's timeline.
const (
	ThreadItemMessage  = "message"
	ThreadItemRequest  = "request"
	ThreadItemDecision = "decision"
	ThreadItemReceipt  = "receipt"
	// ThreadItemService is a service the agent showed its owner to connect (B69.1), drawn from Lens's list.
	ThreadItemService = "service"
	// ThreadItemPlan is a plan the agent made (B69.3) and ThreadItemOption an option it added to one, each drawn from
	// Lens's record of the plan and of the agent's search, never from the agent's words.
	ThreadItemPlan   = "plan"
	ThreadItemOption = "option"
)

// Where an item comes from, in the order items made at the same instant are drawn.
const (
	timelineMessages = iota
	timelineApprovals
	timelineProofs
	timelineCardCharges
	timelineServiceSuggestions // B69.1
	timelinePlans              // B69.3
	timelinePlanItems          // B69.3
	timelineBookings           // B69.8
	timelineQuestions          // B69.44
	timelineLast               = timelineQuestions
)

// ThreadMoney is an amount in its currency's minor units ("LXC" for credits, in µLXC).
type ThreadMoney struct {
	Minor    int64  `json:"minor"`
	Currency string `json:"currency"`
}

// ThreadBy is who decided: the owner, a person by their role, or an approver agent; Kind "" when it was not kept.
type ThreadBy struct {
	Kind    string `json:"kind"` // owner | role | agent | ""
	UserID  string `json:"user_id,omitempty"`
	Role    string `json:"role,omitempty"`
	AgentID string `json:"agent_id,omitempty"`
}

// threadBy reads a decided_by as the audit rows name a caller: "jwt:user:<id>", ":role:<role>" after it for a member
// deciding by their role, or "agent:<id>".
func threadBy(decidedBy, byAgent string) ThreadBy {
	if byAgent != "" {
		return ThreadBy{Kind: "agent", AgentID: byAgent}
	}
	if id, ok := strings.CutPrefix(decidedBy, "agent:"); ok {
		return ThreadBy{Kind: "agent", AgentID: id}
	}
	rest, ok := strings.CutPrefix(decidedBy, "jwt:user:")
	if !ok {
		return ThreadBy{}
	}
	if user, role, ok := strings.Cut(rest, ":role:"); ok {
		return ThreadBy{Kind: "role", UserID: user, Role: role}
	}
	return ThreadBy{Kind: "owner", UserID: rest}
}

// ThreadRequest is an approval the agent asked for, as the request card and then the decision card draw it.
type ThreadRequest struct {
	ApprovalID string      `json:"approval_id"`
	Kind       string      `json:"kind,omitempty"` // "" for a payment or a model, card_challenge for 3-D Secure
	Amount     ThreadMoney `json:"amount"`
	Payee      *Payee      `json:"payee,omitempty"` // none for a request to a model
	Model      string      `json:"model,omitempty"`
	// Rule is why its rules asked (approval_above, quiet_hours, payee_country, …), AsksAbove the amount it was above
	// and LeftThisMonthAfter the month's limit less its spend and this, both in the rules' currency when it was filed.
	Rule               string       `json:"rule"`
	AsksAbove          *ThreadMoney `json:"asks_above"`
	LeftThisMonthAfter *ThreadMoney `json:"left_this_month_after"`
	ExpiresAt          *time.Time   `json:"expires_at"`
	// Outcome is approved, declined or expired on a decision; DecidedAt and By are when and who, null on one that ran out.
	Outcome   string     `json:"outcome,omitempty"`
	DecidedAt *time.Time `json:"decided_at,omitempty"`
	By        *ThreadBy  `json:"by,omitempty"`
}

// ThreadReceipt is a payment the agent made.
type ThreadReceipt struct {
	ID     string      `json:"id"` // its payment record (prf_…), or its card charge
	Amount ThreadMoney `json:"amount"`
	Payee  Payee       `json:"payee"`
	Rail   string      `json:"rail"` // what paid it: account | card | lxc | marketplace_bill
	// Approved is false for a payment inside the agent's rules, true for one its owner, a role or an approver agent
	// approved; ApprovalID and By say which approval and who.
	Approved   bool      `json:"approved"`
	ApprovalID string    `json:"approval_id,omitempty"`
	By         *ThreadBy `json:"by,omitempty"`
}

// ThreadItem is one item of a thread's timeline: one of Message, Request (on a request or a decision) or Receipt.
// An agent's task is a Message by the agent with About naming the card it comes before.
type ThreadItem struct {
	Kind     string             `json:"kind"`
	At       time.Time          `json:"at"`
	About    string             `json:"about,omitempty"`
	Message  *ThreadMessage     `json:"message,omitempty"`
	Request  *ThreadRequest     `json:"request,omitempty"`
	Receipt  *ThreadReceipt     `json:"receipt,omitempty"`
	Service  *ServiceSuggestion `json:"service,omitempty"` // B69.1
	Plan     *Plan              `json:"plan,omitempty"`    // B69.3: the plan as it is now
	Option   *ThreadPlanOption  `json:"option,omitempty"`  // B69.3
	Booking  *ThreadBooking     `json:"booking,omitempty"` // B69.8
	words    *ThreadMessage     // the agent's task on a card
	source   int
	sourceID string
	sortID   int64 // a message's id, ordered as a number

	// Questions are the questions the agent asked its owner at once, with the answers chosen so far (B69.44).
	Questions *ThreadQuestions `json:"questions,omitempty"`
}

// ThreadTimelinePage is one page of a thread's timeline, oldest first.
type ThreadTimelinePage struct {
	AgentID    string       `json:"agent_id"`
	Items      []ThreadItem `json:"items"`
	NextCursor string       `json:"next_cursor,omitempty"` // the page before this one; "" when this is the first
	ReadAt     *time.Time   `json:"read_at"`
}

// timelineKey is an item's place: the instant it was made, its source, and its id within the source.
type timelineKey struct {
	at     time.Time
	source int
	id     string
	num    int64
}

func (it ThreadItem) key() timelineKey {
	return timelineKey{at: it.At, source: it.source, id: it.sourceID, num: it.sortID}
}

func (k timelineKey) compare(o timelineKey) int {
	return cmp.Or(k.at.Compare(o.at), cmp.Compare(k.source, o.source), cmp.Compare(k.num, o.num), strings.Compare(k.id, o.id))
}

func (k timelineKey) cursor() string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(k.at.UnixMicro(), 10) + "." + strconv.Itoa(k.source) + "." + k.id))
}

func parseTimelineCursor(c string) (timelineKey, error) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return timelineKey{}, ErrThreadCursor
	}
	parts := strings.SplitN(string(raw), ".", 3)
	if len(parts) != 3 || parts[2] == "" {
		return timelineKey{}, ErrThreadCursor
	}
	us, err1 := strconv.ParseInt(parts[0], 10, 64)
	src, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || src < timelineMessages || src > timelineLast {
		return timelineKey{}, ErrThreadCursor
	}
	k := timelineKey{at: time.UnixMicro(us), source: src, id: parts[2]}
	if src == timelineMessages || src == timelineServiceSuggestions || src == timelinePlanItems || src == timelineQuestions {
		if k.num, err = strconv.ParseInt(k.id, 10, 64); err != nil {
			return timelineKey{}, ErrThreadCursor
		}
	}
	return k, nil
}

// args are a source's query arguments for the rows before k: $1 the workspace, $2 the agent, $3 k's instant, $4 the
// limit, $5 how far k's source is after this one, so a row at k's instant comes before k when it is above 0, and when
// it is 0 when its id is below $6, k's id as this source orders its ids.
func (k timelineKey) args(source int, workspaceID, agentID string, n int) []any {
	var id any = k.id
	if source == timelineMessages || source == timelineServiceSuggestions || source == timelinePlanItems || source == timelineQuestions {
		id = k.num
	}
	return []any{workspaceID, agentID, k.at, n, k.source - source, id}
}

// ThreadTimeline is one page of the timeline of workspaceID's agent agentID: the newest limit items (1 to
// ThreadPageMax) before cursor ("" for the newest), oldest first, with userID's read marker.
func (s *DualTokenStore) ThreadTimeline(ctx context.Context, workspaceID, agentID, userID, cursor string, limit int) (ThreadTimelinePage, error) {
	page := ThreadTimelinePage{AgentID: agentID, Items: []ThreadItem{}}
	if limit < 1 || limit > ThreadPageMax {
		limit = ThreadPageMax
	}
	if err := threadAgent(ctx, s.pool, workspaceID, agentID); err != nil {
		return page, err
	}
	k := timelineKey{at: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), source: timelineLast + 1}
	if cursor != "" {
		var err error
		if k, err = parseTimelineCursor(cursor); err != nil {
			return page, err
		}
	}
	// Each source's newest limit+1 before the cursor holds every item of the merged page and the one that says there is
	// a page before it.
	var items []ThreadItem
	for _, read := range []func(context.Context, string, string, timelineKey, int) ([]ThreadItem, error){
		s.timelineMessages, s.timelineApprovals, s.timelineProofs, s.timelineCardCharges, s.timelineServiceSuggestions,
		s.timelinePlans, s.timelinePlanItems, s.timelineBookings,
		s.timelineQuestions, // B69.44
	} {
		got, err := read(ctx, workspaceID, agentID, k, limit+1)
		if err != nil {
			return page, err
		}
		items = append(items, got...)
	}
	slices.SortFunc(items, func(a, b ThreadItem) int { return b.key().compare(a.key()) })
	if len(items) > limit {
		items = items[:limit]
		page.NextCursor = items[limit-1].key().cursor()
	}
	slices.Reverse(items)
	for _, it := range items {
		if it.words != nil {
			page.Items = append(page.Items, ThreadItem{Kind: ThreadItemMessage, At: it.At, About: it.About, Message: it.words})
		}
		page.Items = append(page.Items, it)
	}
	read, err := s.threadReadAt(ctx, workspaceID, agentID, userID)
	page.ReadAt = read
	return page, err
}

func (s *DualTokenStore) threadReadAt(ctx context.Context, workspaceID, agentID, userID string) (*time.Time, error) {
	var read time.Time
	err := s.pool.QueryRow(ctx, `SELECT read_at FROM agent_thread_reads WHERE workspace_id = $1 AND agent_id = $2 AND user_id = $3`,
		workspaceID, agentID, userID).Scan(&read)
	switch {
	case err == nil:
		return &read, nil
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	}
	return nil, err
}

func (s *DualTokenStore) timelineMessages(ctx context.Context, workspaceID, agentID string, k timelineKey, n int) ([]ThreadItem, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, author, author_id, body, created_at, COALESCE(reply_stopped, '') FROM agent_thread_messages
		WHERE workspace_id = $1 AND agent_id = $2 AND (created_at < $3 OR (created_at = $3 AND ($5::int > 0 OR ($5::int = 0 AND id < $6))))
		ORDER BY created_at DESC, id DESC LIMIT $4`, k.args(timelineMessages, workspaceID, agentID, n)...)
	if err != nil {
		return nil, fmt.Errorf("economy: thread messages: %w", err)
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ThreadItem, error) {
		var m ThreadMessage
		var id int64
		err := row.Scan(&id, &m.Author, &m.AuthorID, &m.Body, &m.CreatedAt, &m.Stopped)
		m.ID = strconv.FormatInt(id, 10)
		return ThreadItem{Kind: ThreadItemMessage, At: m.CreatedAt, Message: &m, source: timelineMessages, sourceID: m.ID, sortID: id}, err
	})
	if err != nil {
		return nil, err
	}
	msgs := make([]*ThreadMessage, len(items))
	for i := range items {
		msgs[i] = items[i].Message
	}
	return items, s.withAttachments(ctx, workspaceID, agentID, msgs, true) // B69.5
}

// agentWords is the agent's task on the card about, as its own message; nil when it gave none.
func agentWords(agentID, about, task string, at time.Time) *ThreadMessage {
	if task == "" {
		return nil
	}
	return &ThreadMessage{ID: "task:" + about, Author: ThreadAgent, AuthorID: agentID, Body: task, CreatedAt: at}
}

// timelineApprovals reads the agent's approvals as approvals are read everywhere (agentApprovalColumns), so one past its
// life reads expired.
func (s *DualTokenStore) timelineApprovals(ctx context.Context, workspaceID, agentID string, k timelineKey, n int) ([]ThreadItem, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+agentApprovalColumns+`, rule FROM agent_approvals
		WHERE workspace_id = $1 AND agent_id = $2 AND (created_at < $3 OR (created_at = $3 AND ($5::int > 0 OR ($5::int = 0 AND id < $6))))
		ORDER BY created_at DESC, id DESC LIMIT $4`, k.args(timelineApprovals, workspaceID, agentID, n)...)
	if err != nil {
		return nil, fmt.Errorf("economy: thread approvals: %w", err)
	}
	defer rows.Close()
	var out []ThreadItem
	for rows.Next() {
		var rule string
		a, err := scanAgentApproval(withRule{rows, &rule})
		if err != nil {
			return nil, fmt.Errorf("economy: thread approvals: %w", err)
		}
		out = append(out, approvalItem(a, rule))
	}
	return out, rows.Err()
}

// withRule scans an approval's columns and then its rule.
type withRule struct {
	row  pgx.Row
	rule *string
}

func (w withRule) Scan(dest ...any) error { return w.row.Scan(append(dest, w.rule)...) }

func approvalItem(a AgentApproval, rule string) ThreadItem {
	r := ThreadRequest{ApprovalID: a.ID, Kind: a.Kind, Payee: a.Payee, Model: a.Model, Rule: rule, ExpiresAt: a.ExpiresAt,
		Amount: ThreadMoney{Minor: a.AmountULXC, Currency: "LXC"}}
	switch {
	case a.PaidFrom != nil && a.PaidFrom.Currency != "":
		r.Amount = ThreadMoney{Minor: a.PaidFrom.AmountMinor, Currency: a.PaidFrom.Currency}
	case a.Currency != "":
		r.Amount = ThreadMoney{Minor: a.AmountMinor, Currency: a.Currency}
	}
	if a.RulesCurrency != "" {
		if a.AsksAboveMinor != nil {
			r.AsksAbove = &ThreadMoney{Minor: *a.AsksAboveMinor, Currency: a.RulesCurrency}
		}
		if a.BudgetLeftAfterMinor != nil {
			r.LeftThisMonthAfter = &ThreadMoney{Minor: *a.BudgetLeftAfterMinor, Currency: a.RulesCurrency}
		}
	}
	it := ThreadItem{Kind: ThreadItemRequest, At: a.CreatedAt, About: a.ID, Request: &r, source: timelineApprovals, sourceID: a.ID,
		words: agentWords(a.AgentID, a.ID, a.Task, a.CreatedAt)}
	switch a.Status {
	case "approved", "used":
		r.Outcome = "approved"
	case "denied":
		r.Outcome = "declined"
	case "expired":
		r.Outcome = "expired"
	}
	if r.Outcome != "" {
		it.Kind = ThreadItemDecision
		if r.Outcome != "expired" {
			by := threadBy(a.DecidedBy, a.ApprovedByAgentID)
			r.DecidedAt, r.By = a.DecidedAt, &by
		}
	}
	return it
}

// timelineProofs reads the agent's payments from their records: what was sent, and the approval each used. A booking's
// payment (B69.6) is a receipt naming its service once the service booked it, and never while it is not booked.
func (s *DualTokenStore) timelineProofs(ctx context.Context, workspaceID, agentID string, k timelineKey, n int) ([]ThreadItem, error) {
	rows, err := s.pool.Query(ctx, `SELECT p.id, p.created_at, p.sent, p.approval_id, COALESCE(a.decided_by, ''),
			COALESCE(a.approved_by_agent_id, '')
		FROM payment_proofs p LEFT JOIN agent_approvals a ON a.id = p.approval_id AND a.workspace_id = p.workspace_id
		WHERE p.workspace_id = $1 AND p.agent_id = $2 AND (p.created_at < $3 OR (p.created_at = $3 AND ($5::int > 0 OR ($5::int = 0 AND p.id < $6))))
		  AND (p.payment_ref NOT LIKE 'service\_book:%' OR EXISTS (SELECT 1 FROM service_bookings b WHERE b.workspace_id = p.workspace_id
		    AND p.payment_ref = 'service_book:' || b.id || ':' || b.attempt AND b.status = 'booked'))
		ORDER BY p.created_at DESC, p.id DESC LIMIT $4`, k.args(timelineProofs, workspaceID, agentID, n)...)
	if err != nil {
		return nil, fmt.Errorf("economy: thread payments: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ThreadItem, error) {
		var id, approvalID, decidedBy, byAgent string
		var at time.Time
		var raw []byte
		if err := row.Scan(&id, &at, &raw, &approvalID, &decidedBy, &byAgent); err != nil {
			return ThreadItem{}, err
		}
		var sent ProofSent
		if err := json.Unmarshal(raw, &sent); err != nil {
			return ThreadItem{}, fmt.Errorf("economy: thread payment %s: %w", id, err)
		}
		r := ThreadReceipt{ID: id, Amount: ThreadMoney{Minor: sent.AmountMinor, Currency: sent.Currency}, Payee: sent.Payee, Rail: sent.Rail,
			Approved: approvalID != "", ApprovalID: approvalID}
		it := ThreadItem{Kind: ThreadItemReceipt, At: at, About: id, Receipt: &r, source: timelineProofs, sourceID: id}
		if r.Approved {
			by := threadBy(decidedBy, byAgent)
			r.By = &by
		} else {
			it.words = agentWords(agentID, id, sent.Task, at)
		}
		return it, nil
	})
}

// timelineCardCharges reads the charges paid on the agent's single-use cards: their batch was approved before any
// was issued, so each is a payment approved by whoever approved the batch.
func (s *DualTokenStore) timelineCardCharges(ctx context.Context, workspaceID, agentID string, k timelineKey, n int) ([]ThreadItem, error) {
	rows, err := s.pool.Query(ctx, `SELECT ca.partner || ':' || ca.id, ca.created_at, ca.merchant, ca.amount_minor, ca.currency, b.id, b.approved_by
		FROM money_card_authorizations ca JOIN money_cards c ON c.id = ca.card_id JOIN money_card_batches b ON b.id = c.batch_id
		WHERE ca.workspace_id = $1 AND c.workspace_id = $1 AND c.agent_id = $2 AND ca.approved
		  AND (ca.created_at < $3 OR (ca.created_at = $3 AND ($5::int > 0 OR ($5::int = 0 AND ca.partner || ':' || ca.id < $6))))
		ORDER BY ca.created_at DESC, 1 DESC LIMIT $4`, k.args(timelineCardCharges, workspaceID, agentID, n)...)
	if err != nil {
		return nil, fmt.Errorf("economy: thread card charges: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ThreadItem, error) {
		var id, merchant, currency, batch, approvedBy string
		var at time.Time
		var minor int64
		if err := row.Scan(&id, &at, &merchant, &minor, &currency, &batch, &approvedBy); err != nil {
			return ThreadItem{}, err
		}
		by := threadBy(approvedBy, "")
		r := ThreadReceipt{ID: id, Amount: ThreadMoney{Minor: minor, Currency: currency}, Payee: Payee{Kind: "merchant", Name: merchant},
			Rail: "card", Approved: true, ApprovalID: batch, By: &by}
		return ThreadItem{Kind: ThreadItemReceipt, At: at, About: id, Receipt: &r, source: timelineCardCharges, sourceID: id}, nil
	})
}

// timelineServiceSuggestions reads the services the agent showed its owner to connect (B69.1), each drawn from Lens's
// list and the connection in force now, never from anything the agent wrote.
func (s *DualTokenStore) timelineServiceSuggestions(ctx context.Context, workspaceID, agentID string, k timelineKey, n int) ([]ThreadItem, error) {
	rows, err := s.pool.Query(ctx, `SELECT g.id, g.created_at, `+serviceProviderColumns+`,
		c.abilities, c.limit_minor, c.currency, c.created_at
		FROM agent_service_suggestions g JOIN service_providers p ON p.id = g.provider_id
		LEFT JOIN agent_services c ON c.workspace_id = g.workspace_id AND c.agent_id = g.agent_id AND c.provider_id = g.provider_id AND c.revoked_at IS NULL
		WHERE g.workspace_id = $1 AND g.agent_id = $2 AND (g.created_at < $3 OR (g.created_at = $3 AND ($5::int > 0 OR ($5::int = 0 AND g.id < $6))))
		ORDER BY g.created_at DESC, g.id DESC LIMIT $4`, k.args(timelineServiceSuggestions, workspaceID, agentID, n)...)
	if err != nil {
		return nil, fmt.Errorf("economy: thread service suggestions: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ThreadItem, error) {
		var g ServiceSuggestion
		var id int64
		var abilities []string
		var limit *int64
		var currency *string
		var connected *time.Time
		p, err := scanServiceProvider(skipTwo{row, &id, &g.CreatedAt}, &abilities, &limit, &currency, &connected)
		g.ID, g.Service = strconv.FormatInt(id, 10), p
		if connected != nil {
			g.Connection = &AgentService{Service: p, Abilities: abilities, LimitMinor: *limit, Currency: *currency, ConnectedAt: *connected}
		}
		return ThreadItem{Kind: ThreadItemService, At: g.CreatedAt, Service: &g, source: timelineServiceSuggestions, sourceID: g.ID, sortID: id}, err
	})
}

// skipTwo scans a row's first two columns into first and second, then the rest into what Scan is given.
type skipTwo struct {
	row           pgx.Row
	first, second any
}

func (s skipTwo) Scan(dest ...any) error {
	return s.row.Scan(append([]any{s.first, s.second}, dest...)...)
}

// ThreadPlanOption is an option the agent added to a plan (B69.3), with the plan's id and title.
type ThreadPlanOption struct {
	PlanID    string   `json:"plan_id"`
	PlanTitle string   `json:"plan_title"`
	Item      PlanItem `json:"item"`
}

// timelinePlans reads the plans the agent made, each as it is now: its items, days and totals.
func (s *DualTokenStore) timelinePlans(ctx context.Context, workspaceID, agentID string, k timelineKey, n int) ([]ThreadItem, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+planColumns+` FROM plans
		WHERE workspace_id = $1 AND agent_id = $2 AND (created_at < $3 OR (created_at = $3 AND ($5::int > 0 OR ($5::int = 0 AND id < $6))))
		ORDER BY created_at DESC, id DESC LIMIT $4`, k.args(timelinePlans, workspaceID, agentID, n)...)
	if err != nil {
		return nil, fmt.Errorf("economy: thread plans: %w", err)
	}
	plans, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Plan, error) {
		var p Plan
		return p, row.Scan(planDest(&p)...)
	})
	if err != nil {
		return nil, fmt.Errorf("economy: thread plans: %w", err)
	}
	if plans, err = withItems(ctx, s.pool, workspaceID, plans); err != nil {
		return nil, err
	}
	out := make([]ThreadItem, 0, len(plans))
	for i := range plans {
		p := &plans[i]
		out = append(out, ThreadItem{Kind: ThreadItemPlan, At: p.CreatedAt, About: p.ID, Plan: p, source: timelinePlans, sourceID: p.ID})
	}
	return out, nil
}

// timelinePlanItems reads the options the agent added to its plans, each in its state now.
func (s *DualTokenStore) timelinePlanItems(ctx context.Context, workspaceID, agentID string, k timelineKey, n int) ([]ThreadItem, error) {
	rows, err := s.pool.Query(ctx, `SELECT i.id, i.plan_id, i.provider_id, i.ref, i.kind, COALESCE(to_char(i.day, 'YYYY-MM-DD'), ''), i.title,
			i.place, i.starts_at, i.ends_at, i.price_minor, i.currency, i.cancellable_until, i.holds_until, i.picture_url, i.source,
			i.test, i.state, i.created_at, p.title
		FROM plan_items i JOIN plans p ON p.id = i.plan_id AND p.workspace_id = i.workspace_id
		WHERE i.workspace_id = $1 AND p.agent_id = $2 AND (i.created_at < $3 OR (i.created_at = $3 AND ($5::int > 0 OR ($5::int = 0 AND i.id < $6))))
		ORDER BY i.created_at DESC, i.id DESC LIMIT $4`, k.args(timelinePlanItems, workspaceID, agentID, n)...)
	if err != nil {
		return nil, fmt.Errorf("economy: thread plan options: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ThreadItem, error) {
		var o ThreadPlanOption
		var err error
		o.PlanID, o.Item, err = scanPlanItem(withRule{row, &o.PlanTitle})
		num, _ := strconv.ParseInt(o.Item.ID, 10, 64)
		return ThreadItem{Kind: ThreadItemOption, At: o.Item.AddedAt, About: o.PlanID, Option: &o, source: timelinePlanItems,
			sourceID: o.Item.ID, sortID: num}, err
	})
}
