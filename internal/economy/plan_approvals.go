package economy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/money"
)

// plan_approvals.go — B69.9: ONE SIGNED YES FOR A WHOLE PLAN.
//
// An agent asks once for a plan (RequestPlanApproval, MCP plan_request_approval). Lens builds a plan approval naming the
// plan, every chosen item not yet booked (its service, reference, kind, dates, title and price) and the total, and the
// SHA-256 digest of exactly that (planDigest). It is filed as today's approval (agent_approvals, under its own
// fingerprint, which holds the digest, so it has its own fresh challenge), and the owner signs it with their passkey or
// device key exactly as every approval is signed: the statement they sign shows the plan with its items, total and
// digest (ProofShown.Plan), so the signature covers them.
//
// After the signed yes the agent books each item with service_book, and the item is not asked about again
// (planCover): only while the approval is approved and unexpired, the item is one it names with the same service,
// reference, kind and dates, the price is not above the signed amount in the signed currency, the item was not booked
// under it before, and what was booked under it with this item stays within the signed total. Anything else (an item
// added, a dearer price, another date) is not covered: the booking is judged by the agent's rules as any booking is, so
// above them it files today's approval for that item and books nothing until a new yes. A plan approval whose kept
// items, total or digest do not match each other, or the statement the owner signed, books nothing (ErrPlanApprovalTampered).
// Every other rule still judges each booking, its payment keeps B69.6's key, and B69.6's package guard still applies,
// both to the whole plan when it is asked for and to each booking.

// ProofRulePlan names a plan approval (B69.9) on the approval and on each booking's payment record.
const ProofRulePlan = "plan"

// ErrPlanApprovalTampered: what a plan approval keeps does not match what the owner signed, so nothing books under it.
var ErrPlanApprovalTampered = errors.New("economy: this plan approval does not match what the owner signed, so nothing is booked under it")

// PlanShownItem is one item a plan approval names.
type PlanShownItem struct {
	ItemID      string     `json:"item_id"`
	Service     string     `json:"service"`
	Ref         string     `json:"ref"`
	Kind        string     `json:"kind"`
	Day         string     `json:"day,omitempty"`
	From        *time.Time `json:"from,omitempty"`
	To          *time.Time `json:"to,omitempty"`
	Title       string     `json:"title"`
	AmountMinor int64      `json:"amount_minor"` // 0: no money moves for it
	Currency    string     `json:"currency,omitempty"`
}

// PlanShown is a plan approval as the owner is shown it and signs it: the plan, its items, their total and the digest
// of all three.
type PlanShown struct {
	PlanID     string          `json:"plan_id"`
	Title      string          `json:"title"`
	Items      []PlanShownItem `json:"items"`
	Currency   string          `json:"currency"`
	TotalMinor int64           `json:"total_minor"`
	Digest     string          `json:"digest"`
}

// planDigest is the hex SHA-256 of the plan id, its items in the order named, each with its amount and currency, and
// the total: what a plan approval's signature covers.
func planDigest(planID, currency string, total int64, items []PlanShownItem) string {
	b, _ := json.Marshal(struct {
		Version  string          `json:"version"`
		PlanID   string          `json:"plan_id"`
		Items    []PlanShownItem `json:"items"`
		Currency string          `json:"currency"`
		Total    int64           `json:"total_minor"`
	}{"talyvor.plan_approval.v1", planID, items, currency, total})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// sound is whether p's items add up to its total in its currency and its digest is theirs.
func (p PlanShown) sound() bool {
	var sum int64
	for _, it := range p.Items {
		if it.AmountMinor < 0 || (it.AmountMinor > 0 && it.Currency != p.Currency) {
			return false
		}
		sum += it.AmountMinor
	}
	return sum == p.TotalMinor && p.Digest == planDigest(p.PlanID, p.Currency, p.TotalMinor, p.Items)
}

// PlanApproval is the answer to an agent's ask for a plan: the approval filed and what it names.
type PlanApproval struct {
	ApprovalID string    `json:"approval_id"`
	Status     string    `json:"status"`
	Plan       PlanShown `json:"plan"`
}

// RequestPlanApproval files, for workspaceID's agent agentID, one approval for every chosen item of its own plan
// planID not yet booked, as this file says, and answers it: pending until the owner decides, approved once they did.
// Asked again for the same plan unchanged, it answers the same approval.
func (s *DualTokenStore) RequestPlanApproval(ctx context.Context, workspaceID, agentID, planID string) (PlanApproval, error) {
	if s.serviceDoors == nil {
		return PlanApproval{}, fmt.Errorf("%w: no service books yet", ErrServiceNotYet)
	}
	if err := threadAgent(ctx, s.pool, workspaceID, agentID); err != nil {
		return PlanApproval{}, err
	}
	p, err := s.GetPlan(ctx, workspaceID, planID)
	if err != nil {
		return PlanApproval{}, err
	}
	if p.AgentID != agentID {
		return PlanApproval{}, ErrPlanNotYours
	}
	shown := PlanShown{PlanID: p.ID, Title: p.Title, Items: []PlanShownItem{}}
	kinds, protected, names := []string{}, true, []string{}
	for _, it := range p.Items {
		if it.State != PlanItemChosen {
			continue
		}
		conn, err := s.AuthorizeServiceCall(ctx, workspaceID, agentID, it.Service, ServiceBook)
		if err != nil {
			return PlanApproval{}, err
		}
		if conn.Service.Mode != "test" {
			return PlanApproval{}, fmt.Errorf("%w: bookings at a live service wait for a live service and the launch partner", ErrServiceNotYet)
		}
		item := PlanShownItem{ItemID: it.ID, Service: it.Service, Ref: it.Ref, Kind: it.Kind, Day: it.Day, From: it.From, To: it.To, Title: it.Title}
		if it.Price != nil && it.Price.Minor > 0 {
			if shown.Currency != "" && it.Price.Currency != shown.Currency {
				return PlanApproval{}, fmt.Errorf("%w: one plan approval is for one currency; this plan's chosen items are in %s and %s, so ask for each item",
					ErrPlan, shown.Currency, it.Price.Currency)
			}
			item.AmountMinor, item.Currency, shown.Currency = it.Price.Minor, it.Price.Currency, it.Price.Currency
			shown.TotalMinor += it.Price.Minor
		}
		shown.Items = append(shown.Items, item)
		kinds, protected = append(kinds, it.Kind), protected && s.serviceDoors.Protected(it.Service)
		if !slices.Contains(names, conn.Service.Name) {
			names = append(names, conn.Service.Name)
		}
	}
	if shown.TotalMinor == 0 {
		return PlanApproval{}, fmt.Errorf("%w: nothing chosen in this plan costs anything to book, so there is nothing to approve; book it with service_book", ErrPlan)
	}
	// B69.6's package guard, for the whole plan: with what Lens has booked of it already.
	rows, err := s.pool.Query(ctx, `SELECT kind FROM service_bookings WHERE workspace_id = $1 AND plan_id = $2 AND status IN ($3, $4)`,
		workspaceID, planID, BookingBooking, BookingBooked)
	if err != nil {
		return PlanApproval{}, fmt.Errorf("economy: plan approval: %w", err)
	}
	booked, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return PlanApproval{}, fmt.Errorf("economy: plan approval: %w", err)
	}
	if kinds = append(kinds, booked...); !protected && len(kinds) > 1 && slices.ContainsFunc(kinds, func(k string) bool { return travelKinds[k] || stayKinds[k] }) {
		return PlanApproval{}, ErrServicePackage
	}
	shown.Digest = planDigest(shown.PlanID, shown.Currency, shown.TotalMinor, shown.Items)
	from, err := s.payingAccount(ctx, workspaceID, OutsidePayment{AgentID: agentID, Currency: shown.Currency})
	if err != nil {
		return PlanApproval{}, err
	}
	value, err := s.moneyValue(ctx, money.Op{Route: money.Route{Workspace: workspaceID}, Amount: money.Amount{Minor: shown.TotalMinor, Asset: shown.Currency},
		Key: "plan_approval:" + planID + ":" + shown.Digest})
	if err != nil {
		return PlanApproval{}, err
	}
	items, err := json.Marshal(shown.Items)
	if err != nil {
		return PlanApproval{}, err
	}
	fp := sha256.Sum256([]byte("plan_approval\x00" + planID + "\x00" + shown.Digest))
	fingerprint := hex.EncodeToString(fp[:])
	if _, err := s.pool.Exec(ctx, `INSERT INTO plan_approvals (workspace_id, agent_id, fingerprint, plan_id, title, items, currency, total_minor, digest)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT DO NOTHING`,
		workspaceID, agentID, fingerprint, planID, shown.Title, string(items), shown.Currency, shown.TotalMinor, shown.Digest); err != nil {
		return PlanApproval{}, fmt.Errorf("economy: plan approval: %w", err)
	}
	n := strconv.Itoa(len(shown.Items)) + " bookings"
	if len(shown.Items) == 1 {
		n = "1 booking"
	}
	need := &ApprovalNeededError{AmountULXC: value, workspaceID: workspaceID, agentID: agentID, rule: ProofRulePlan, req: AgentRequest{Payment: true,
		Fingerprint: fingerprint, Payee: Payee{Kind: "merchant", ID: "plan:" + planID, Name: strings.Join(names, ", ")},
		Memo:     minorString(shown.TotalMinor, shown.Currency) + " to book " + shown.Title + " · " + n,
		PaidFrom: PaidFrom{Kind: "account", AccountID: from.id, Currency: shown.Currency, AmountMinor: shown.TotalMinor, funding: FundingTest}}}
	var filed *ApprovalNeededError
	if err := s.fileApproval(ctx, need); !errors.As(err, &filed) {
		return PlanApproval{}, err
	}
	out := PlanApproval{ApprovalID: filed.ApprovalID, Plan: shown}
	if err := s.pool.QueryRow(ctx, `SELECT status FROM agent_approvals WHERE id = $1`, filed.ApprovalID).Scan(&out.Status); err != nil {
		return PlanApproval{}, fmt.Errorf("economy: plan approval: %w", err)
	}
	return out, nil
}

// plansOfApprovals reads, for those of ids that are plan approvals, the plan each names, as kept.
func plansOfApprovals(ctx context.Context, q pgxDB, workspaceID string, ids []string) (map[string]*PlanShown, error) {
	rows, err := q.Query(ctx, `SELECT a.id, p.plan_id, p.title, p.items, p.currency, p.total_minor, p.digest
		FROM agent_approvals a JOIN plan_approvals p ON p.workspace_id = a.workspace_id AND p.agent_id = a.agent_id AND p.fingerprint = a.fingerprint
		WHERE a.id = ANY($1) AND a.workspace_id = $2`, ids, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("economy: plan approval: %w", err)
	}
	defer rows.Close()
	out := map[string]*PlanShown{}
	for rows.Next() {
		var id string
		var items []byte
		p := &PlanShown{}
		if err := rows.Scan(&id, &p.PlanID, &p.Title, &items, &p.Currency, &p.TotalMinor, &p.Digest); err != nil {
			return nil, fmt.Errorf("economy: plan approval: %w", err)
		}
		if err := json.Unmarshal(items, &p.Items); err != nil {
			return nil, fmt.Errorf("economy: plan approval: %w", err)
		}
		out[id] = p
	}
	return out, rows.Err()
}

// withPlans sets the plan each of approvals that is a plan approval names.
func withPlans(ctx context.Context, q pgxDB, workspaceID string, approvals []AgentApproval) error {
	ids := make([]string, 0, len(approvals))
	for _, a := range approvals {
		ids = append(ids, a.ID)
	}
	plans, err := plansOfApprovals(ctx, q, workspaceID, ids)
	if err != nil {
		return err
	}
	for i := range approvals {
		approvals[i].Plan = plans[approvals[i].ID]
	}
	return nil
}

// planCover is the approved plan approval of b's plan that covers b, as this file says, inside tx and under the plan's
// lock, used as the payment's record shows it; nil when none does.
func (s *DualTokenStore) planCover(ctx context.Context, tx pgx.Tx, b ServiceBooking) (*usedApproval, error) {
	minor, currency := b.amount()
	var cur PlanShownItem
	var day *time.Time
	err := tx.QueryRow(ctx, `SELECT provider_id, ref, kind, day, starts_at, ends_at FROM plan_items WHERE id = $1 AND plan_id = $2 AND workspace_id = $3`,
		b.ItemID, b.PlanID, b.workspaceID).Scan(&cur.Service, &cur.Ref, &cur.Kind, &day, &cur.From, &cur.To)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("economy: plan approval: %w", err)
	}
	if day != nil {
		cur.Day = day.Format(time.DateOnly)
	}
	rows, err := tx.Query(ctx, `SELECT a.id, a.owner_statement, COALESCE(a.owner_signature::text, ''), a.owner_key_kind, a.owner_key_id, a.decided_at,
			a.approved_by_agent_id, a.agent_evidence, p.plan_id, p.title, p.items, p.currency, p.total_minor, p.digest
		FROM agent_approvals a JOIN plan_approvals p ON p.workspace_id = a.workspace_id AND p.agent_id = a.agent_id AND p.fingerprint = a.fingerprint
		WHERE a.workspace_id = $1 AND a.agent_id = $2 AND p.plan_id = $3 AND a.status = 'approved' AND a.expires_at > now()
		ORDER BY a.decided_at DESC, a.id`, b.workspaceID, b.agentID, b.PlanID)
	if err != nil {
		return nil, fmt.Errorf("economy: plan approval: %w", err)
	}
	type approved struct {
		u    usedApproval
		plan PlanShown
	}
	var all []approved
	for rows.Next() {
		var a approved
		var signature, approver, evidence string
		var items []byte
		if err := rows.Scan(&a.u.shown.ApprovalID, &a.u.statement, &signature, &a.u.keyKind, &a.u.keyID, &a.u.signedAt,
			&approver, &evidence, &a.plan.PlanID, &a.plan.Title, &items, &a.plan.Currency, &a.plan.TotalMinor, &a.plan.Digest); err != nil {
			rows.Close()
			return nil, fmt.Errorf("economy: plan approval: %w", err)
		}
		if json.Unmarshal(items, &a.plan.Items) != nil {
			a.plan.Digest = "" // unreadable: not sound
		}
		a.u.signature = []byte(signature)
		if approver != "" { // approved by an approver agent within its limits (B45.28), as useApproval records it
			a.u.keyKind, a.u.keyID = "approver_agent", approver
			a.u.signature, _ = json.Marshal(map[string]string{"evidence": evidence})
		}
		all = append(all, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("economy: plan approval: %w", err)
	}
	for _, a := range all {
		if !a.plan.sound() {
			return nil, ErrPlanApprovalTampered
		}
		shown, err := shownApprovals(ctx, tx, b.workspaceID, []string{a.u.shown.ApprovalID})
		if err != nil {
			return nil, err
		}
		if len(shown) != 1 {
			return nil, ErrPlanApprovalTampered
		}
		a.u.shown = shown[0]
		if a.u.statement != "" { // signed: by exactly this plan, these items, this total and this digest
			st, ok := statementShows(a.u.statement, a.u.shown.ApprovalID)
			if !ok || st.Plan == nil || !st.Plan.sound() || st.Plan.Digest != a.plan.Digest {
				return nil, ErrPlanApprovalTampered
			}
			a.u.shown = st
		}
		i := slices.IndexFunc(a.plan.Items, func(it PlanShownItem) bool { return it.ItemID == b.ItemID })
		if i < 0 {
			continue // an item added since: not this approval's
		}
		signed := a.plan.Items[i]
		if signed.Service != cur.Service || signed.Ref != cur.Ref || signed.Kind != cur.Kind || signed.Day != cur.Day ||
			!sameTime(signed.From, cur.From) || !sameTime(signed.To, cur.To) {
			continue // another date, or another thing
		}
		if minor > signed.AmountMinor || (minor > 0 && currency != a.plan.Currency) {
			continue // dearer than signed
		}
		var before bool
		var spent int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(bool_or(plan_item_id = $3), false), COALESCE(sum(amount_minor), 0)::bigint
			FROM service_bookings WHERE workspace_id = $1 AND plan_approval_id = $2 AND id <> $4 AND status IN ($5, $6)`,
			b.workspaceID, a.u.shown.ApprovalID, b.ItemID, b.ID, BookingBooking, BookingBooked).Scan(&before, &spent); err != nil {
			return nil, fmt.Errorf("economy: plan approval: %w", err)
		}
		if before || spent+minor > a.plan.TotalMinor {
			continue // booked under it once already, or past its total
		}
		return &a.u, nil
	}
	return nil, nil
}

func sameTime(a, b *time.Time) bool {
	return (a == nil) == (b == nil) && (a == nil || a.Equal(*b))
}
