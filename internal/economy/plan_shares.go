package economy

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/partners"
)

// plan_shares.go — B69.4: SHARE A PLAN BY LINK, AND THE PUBLIC PLAN PAGE'S READ.
//
// The owner shares a plan as a link (at most one live link a plan) and chooses what the page shows: the prices, and
// who is going. The link holds a token of 32 URL-safe characters from crypto/rand, the whole credential of the public
// read. Changing what it shows keeps the token; switching the link off deletes it, so the token answers
// ErrPlanShareNotFound from then on and sharing again makes a new one.
//
// THE PUBLIC READ answers only PublicPlan's fields: whether the plan is booked (B69.47), the plan's title, its days, and each item's day, kind, title,
// picture and whether it is chosen; each item's price and the totals only when the owner chose Prices; the name of the
// person who shared it only when they chose Who is going, and only the name their chat profile shows. Never a
// service's reference or booking code, a payment, the workspace, the agent or its balance, or any id.

// ErrPlanShareNotFound is a token that is not a live link: never made, switched off, or its plan gone.
var ErrPlanShareNotFound = errors.New("economy: no such plan link")

// PlanShareFields are what the owner chose the page shows.
type PlanShareFields struct {
	Prices bool `json:"prices"`
	Who    bool `json:"who"`
}

// PlanShare is a plan's live link, as its owner sees it.
type PlanShare struct {
	ID        string          `json:"id"`
	PlanID    string          `json:"plan_id"`
	Token     string          `json:"token"`
	Shows     PlanShareFields `json:"shows"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// PublicPlanItem is one item of a shared plan, as the page shows it.
type PublicPlanItem struct {
	Day        string          `json:"day,omitempty"`
	Kind       string          `json:"kind"`
	Title      string          `json:"title"`
	PictureURL string          `json:"picture_url,omitempty"`
	Chosen     bool            `json:"chosen"`
	Price      *partners.Money `json:"price,omitempty"` // only with Prices on; absent too when the service gave none
}

// PublicPlanTotal is a shared plan's chosen items in one currency, with Prices on.
type PublicPlanTotal struct {
	Currency        string `json:"currency"`
	TotalMinor      int64  `json:"total_minor"`
	EachPersonMinor int64  `json:"each_person_minor"`
}

// The public read's status: a draft or shared plan reads as not booked, so the page never tells them apart.
const (
	PublicPlanNotBooked = "not_booked"
	PublicPlanBooked    = "booked"
	PublicPlanCancelled = "cancelled"
)

// PublicPlan is everything GET /v1/public/plan-shares/{token} answers.
type PublicPlan struct {
	Status    string            `json:"status"` // not_booked | booked | cancelled
	Title     string            `json:"title"`
	Days      []string          `json:"days"`
	Items     []PublicPlanItem  `json:"items"`
	Totals    []PublicPlanTotal `json:"totals,omitempty"`    // only with Prices on
	SharedBy  string            `json:"shared_by,omitempty"` // only with Who is going on, and only a chat profile's name
	SharedAt  time.Time         `json:"shared_at"`
	UpdatedAt time.Time         `json:"updated_at"`
}

var planShareToken = regexp.MustCompile(`^[A-Za-z0-9_-]{32}$`)

const planShareColumns = `id, plan_id, token, show_prices, show_who, created_at, updated_at`

func planShareDest(s *PlanShare) []any {
	return []any{&s.ID, &s.PlanID, &s.Token, &s.Shows.Prices, &s.Shows.Who, &s.CreatedAt, &s.UpdatedAt}
}

// SharePlan gives planID of workspaceID a live link showing shows, or, when it has one, changes what it shows and
// keeps its token. sharedBy is the person sharing it, whose chat profile's name the page shows while Who is going is on.
func (s *DualTokenStore) SharePlan(ctx context.Context, workspaceID, planID, sharedBy string, shows PlanShareFields) (PlanShare, error) {
	var out PlanShare
	secret := make([]byte, 24) // 32 URL-safe base64 characters
	if _, err := rand.Read(secret); err != nil {
		return out, fmt.Errorf("economy: plan link: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := getPlan(ctx, tx, workspaceID, planID, true); err != nil {
		return out, err
	}
	id := "pls_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	err = tx.QueryRow(ctx, `INSERT INTO plan_shares (id, workspace_id, plan_id, token, show_prices, show_who, shared_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (plan_id) DO UPDATE SET show_prices = EXCLUDED.show_prices, show_who = EXCLUDED.show_who,
			shared_by = EXCLUDED.shared_by, updated_at = now()
		RETURNING `+planShareColumns,
		id, workspaceID, planID, base64.RawURLEncoding.EncodeToString(secret), shows.Prices, shows.Who, sharedBy).Scan(planShareDest(&out)...)
	if err != nil {
		return out, fmt.Errorf("economy: plan link: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE plans SET status = 'shared', updated_at = now() WHERE id = $1 AND status = 'draft'`, planID); err != nil {
		return out, fmt.Errorf("economy: plan link: %w", err)
	}
	return out, tx.Commit(ctx)
}

// PlanShareOf reads planID's live link; ErrPlanShareNotFound when it has none, ErrPlanNotFound when the plan is not
// workspaceID's.
func (s *DualTokenStore) PlanShareOf(ctx context.Context, workspaceID, planID string) (PlanShare, error) {
	var out PlanShare
	if _, err := getPlan(ctx, s.pool, workspaceID, planID, false); err != nil {
		return out, err
	}
	err := s.pool.QueryRow(ctx, `SELECT `+planShareColumns+` FROM plan_shares WHERE plan_id = $1 AND workspace_id = $2`,
		planID, workspaceID).Scan(planShareDest(&out)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrPlanShareNotFound
	}
	if err != nil {
		return out, fmt.Errorf("economy: plan link: %w", err)
	}
	return out, nil
}

// UnsharePlan switches planID's link off: the token answers ErrPlanShareNotFound from now on. ErrPlanShareNotFound
// when it had none, ErrPlanNotFound when the plan is not workspaceID's.
func (s *DualTokenStore) UnsharePlan(ctx context.Context, workspaceID, planID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := getPlan(ctx, tx, workspaceID, planID, true); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM plan_shares WHERE plan_id = $1 AND workspace_id = $2`, planID, workspaceID)
	if err != nil {
		return fmt.Errorf("economy: plan link: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrPlanShareNotFound
	}
	if _, err := tx.Exec(ctx, `UPDATE plans SET status = 'draft', updated_at = now() WHERE id = $1 AND status = 'shared'`, planID); err != nil {
		return fmt.Errorf("economy: plan link: %w", err)
	}
	return tx.Commit(ctx)
}

// PublicPlanShare is the public page's read of token: only the fields the owner chose. ErrPlanShareNotFound for
// anything that is not a live link.
func (s *DualTokenStore) PublicPlanShare(ctx context.Context, token string) (PublicPlan, error) {
	var out PublicPlan
	if !planShareToken.MatchString(token) {
		return out, ErrPlanShareNotFound
	}
	var workspaceID, planID, name string
	var shows PlanShareFields
	err := s.pool.QueryRow(ctx, `SELECT ps.workspace_id, ps.plan_id, ps.show_prices, ps.show_who, ps.created_at,
			CASE WHEN ps.show_who THEN COALESCE(cp.name, '') ELSE '' END
		FROM plan_shares ps LEFT JOIN chat_profiles cp ON ps.shared_by <> '' AND cp.user_id = ps.shared_by
		WHERE ps.token = $1`, token).Scan(&workspaceID, &planID, &shows.Prices, &shows.Who, &out.SharedAt, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrPlanShareNotFound
	}
	if err != nil {
		return out, fmt.Errorf("economy: plan link: %w", err)
	}
	p, err := getPlan(ctx, s.pool, workspaceID, planID, false)
	if errors.Is(err, ErrPlanNotFound) {
		return out, ErrPlanShareNotFound
	}
	if err != nil {
		return out, err
	}
	switch p.Status {
	case "booked":
		out.Status = PublicPlanBooked
	case "cancelled":
		out.Status = PublicPlanCancelled
	default:
		out.Status = PublicPlanNotBooked
	}
	out.Title, out.Days, out.UpdatedAt, out.Items = p.Title, p.Days, p.UpdatedAt, make([]PublicPlanItem, 0, len(p.Items))
	for _, it := range p.Items {
		pi := PublicPlanItem{Day: it.Day, Kind: it.Kind, Title: it.Title, PictureURL: it.PictureURL, Chosen: it.State == PlanItemChosen || it.State == PlanItemBooked}
		if shows.Prices {
			pi.Price = it.Price
		}
		out.Items = append(out.Items, pi)
	}
	if shows.Prices {
		for _, t := range p.Totals {
			out.Totals = append(out.Totals, PublicPlanTotal{Currency: t.Currency, TotalMinor: t.TotalMinor, EachPersonMinor: t.EachPersonMinor})
		}
	}
	if shows.Who {
		out.SharedBy = name
	}
	return out, nil
}
