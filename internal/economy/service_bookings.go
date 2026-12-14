package economy

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/screening"
)

// service_bookings.go — B69.6: BOOK ONE ITEM IN SANDBOX THROUGH TODAY'S SIGNED APPROVAL.
//
// An agent holding the book ability at a service (B69.1) books one chosen item of its own plan (B69.3) there
// (BookPlanItem, MCP service_book), at the full price the plan holds for it, from its own account in that currency.
//
// THE RULES. The agent's rules judge the payment as they judge any money leaving it, with the service as its payee.
// Inside them and inside the service connection's own limit for one booking, it books and reports. Above either, it
// files today's approval (agent_approvals, under the booking's own fingerprint) and books nothing: the owner decides it
// in the approvals inbox, signed with their passkey or device key as every approval is, and the agent asks again; only
// then, the approval used up in the same transaction, does the money move.
//
// THE ORDER. Hold the money (the agent's account to the payments-out hold, as a payment out holds it), book with the
// service, then post the payment from the hold, its entry naming the service. If the service does not book it, the
// hold goes back and nothing is posted. If the service did not answer, the money stays held and asking again asks the
// service again under the same key, so it books once. If posting fails after a confirmed booking, it is tried again
// with the same key until it lands, and the booking is flagged for an operator until it does.
//
// ONCE. The key holds the workspace, the agent, the plan, the item and the amount: the same item at the same price
// asked again is the same booking, and it books and pays at most once. Prices are whole minor units, so nothing rounds:
// a charge in a fraction would round up. An item the service gave no full price for books with no money moved.
//
// SANDBOX ONLY. A live service is refused until a live service and the launch partner exist; the money is test money.
//
// THE PACKAGE GUARD (v7 plan, hard truth 3). With no protected service Lens books, of one plan, only one travel item
// alone, one stay alone, or events and tables with neither travel nor a stay (car hire is travel). Anything that would
// make what Lens has booked of a plan mix travel or a stay with any other item is refused with ErrServicePackage,
// unless the service says it carries package protection.

// The states of a booking.
const (
	BookingAsked            = "asked"
	BookingAwaitingApproval = "awaiting_approval"
	BookingBooking          = "booking" // the money held; the service asked
	BookingBooked           = "booked"
	BookingFailed           = "failed" // the service did not book it; what was held went back
)

// serviceBookingPostTries is how many times a confirmed booking's payment is posted before it is flagged for an
// operator; asked again, it is tried again.
const serviceBookingPostTries = 3

var (
	ErrServicePackage = errors.New("A trip with travel and a stay waits for a protected partner.") //nolint:staticcheck // ST1005: shown as the card's words
	ErrServiceBooking = errors.New("economy: service booking")
)

// travelKinds and stayKinds are what the package guard counts as travel and as a stay.
var (
	travelKinds = map[string]bool{"flights": true, "trains": true, "cars": true, "car_hire": true, "transfers": true}
	stayKinds   = map[string]bool{"stays": true}
)

// ServiceBooking is one booking an agent asked for, as its agent and its owner read it. The service's own reference
// for it is kept by Lens and never in it.
type ServiceBooking struct {
	ID          string          `json:"id"`
	PlanID      string          `json:"plan_id"`
	ItemID      string          `json:"item_id"`
	Service     string          `json:"service"`
	ServiceName string          `json:"service_name"`
	Kind        string          `json:"kind"`
	Title       string          `json:"title"`
	Price       *partners.Money `json:"price"` // null: no money moves
	Status      string          `json:"status"`
	ApprovalID  string          `json:"approval_id,omitempty"`
	Detail      string          `json:"detail,omitempty"`
	Test        bool            `json:"test"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`

	workspaceID, agentID, ref, key, funding, holdAccountID, paidFrom, code string
	paidFromPot                                                            string // B69.11: the plan's account its pot moved to, when the hold came from it
	attempt                                                                int
	paid                                                                   bool
	travellerIDs                                                           []string // B69.7: who it is for; opened only in bookHeld
}

const serviceBookingCols = `id, workspace_id, agent_id, plan_id, plan_item_id, provider_id, service_name, ref, kind, title, amount_minor, currency,
	funding, idempotency_key, status, attempt, approval_id, hold_account_id, paid_from, booking_code, paid, detail, created_at, updated_at,
	traveller_ids, paid_from_pot`

func scanServiceBooking(row pgx.Row) (ServiceBooking, error) {
	var b ServiceBooking
	var item, minor int64
	var currency string
	err := row.Scan(&b.ID, &b.workspaceID, &b.agentID, &b.PlanID, &item, &b.Service, &b.ServiceName, &b.ref, &b.Kind, &b.Title, &minor, &currency,
		&b.funding, &b.key, &b.Status, &b.attempt, &b.ApprovalID, &b.holdAccountID, &b.paidFrom, &b.code, &b.paid, &b.Detail, &b.CreatedAt, &b.UpdatedAt,
		&b.travellerIDs, &b.paidFromPot)
	b.ItemID, b.Test = strconv.FormatInt(item, 10), b.funding == FundingTest
	if minor > 0 {
		b.Price = &partners.Money{Minor: minor, Currency: currency}
	}
	return b, err
}

func (b ServiceBooking) amount() (int64, string) {
	if b.Price == nil {
		return 0, ""
	}
	return b.Price.Minor, b.Price.Currency
}

// ref is the reference the rules judge this attempt of b by, and its spend counts under.
func (b ServiceBooking) rulesRef() string {
	return "service_book:" + b.ID + ":" + strconv.Itoa(b.attempt)
}

// serviceBookingKey is the key of agentID's booking of item itemID of planID at minor in currency.
func serviceBookingKey(workspaceID, agentID, planID, itemID string, minor int64, currency string) string {
	return "service_book:" + workspaceID + ":" + agentID + ":" + planID + ":" + itemID + ":" + strconv.FormatInt(minor, 10) + ":" + currency
}

const (
	serviceBookingQuery       = `SELECT ` + serviceBookingCols + ` FROM service_bookings WHERE workspace_id = $1 AND idempotency_key = $2`
	serviceBookingLockedQuery = serviceBookingQuery + ` FOR UPDATE`
)

func (s *DualTokenStore) serviceBooking(ctx context.Context, q pgxDB, workspaceID, key string, lock bool) (ServiceBooking, error) {
	if lock {
		return scanServiceBooking(q.QueryRow(ctx, serviceBookingLockedQuery, workspaceID, key))
	}
	return scanServiceBooking(q.QueryRow(ctx, serviceBookingQuery, workspaceID, key))
}

// BookPlanItem books, for workspaceID's agent agentID, item itemID of its own plan planID at the service that offered
// it, as this file says. It answers the booking as it stands: booked, or waiting for the owner's approval (with the
// *ApprovalNeededError naming it); asked again once the owner approved, it books.
func (s *DualTokenStore) BookPlanItem(ctx context.Context, workspaceID, agentID, planID, itemID string) (ServiceBooking, error) {
	return s.BookPlanItemFor(ctx, workspaceID, agentID, planID, itemID, nil)
}

// BookPlanItemFor is BookPlanItem for the workspace's travellers travellerIDs (B69.7): their details go, from Lens's
// locked store, to the service in the call that books it, and nowhere else. Until the money is held, asking again with
// other travellers changes who it is for; nil keeps who it was for.
func (s *DualTokenStore) BookPlanItemFor(ctx context.Context, workspaceID, agentID, planID, itemID string, travellerIDs []string) (ServiceBooking, error) {
	if s.serviceDoors == nil {
		return ServiceBooking{}, fmt.Errorf("%w: no service books yet", ErrServiceNotYet)
	}
	if s.travellerRing == nil {
		return ServiceBooking{}, ErrBookingNoCustody // B69.8: a booking's code could not be kept
	}
	if err := threadAgent(ctx, s.pool, workspaceID, agentID); err != nil {
		return ServiceBooking{}, err
	}
	p, err := s.GetPlan(ctx, workspaceID, planID)
	if err != nil {
		return ServiceBooking{}, err
	}
	if p.AgentID != agentID {
		return ServiceBooking{}, ErrPlanNotYours
	}
	var it *PlanItem
	for i := range p.Items {
		if p.Items[i].ID == itemID {
			it = &p.Items[i]
		}
	}
	if it == nil {
		return ServiceBooking{}, ErrPlanNotFound
	}
	if it.State != PlanItemChosen && it.State != PlanItemBooked {
		return ServiceBooking{}, fmt.Errorf("%w: only a chosen item is booked; this one is %s", ErrPlan, it.State)
	}
	conn, err := s.AuthorizeServiceCall(ctx, workspaceID, agentID, it.Service, ServiceBook)
	if err != nil {
		return ServiceBooking{}, err
	}
	if conn.Service.Mode != "test" {
		return ServiceBooking{}, fmt.Errorf("%w: bookings at a live service wait for a live service and the launch partner", ErrServiceNotYet)
	}
	var minor int64
	currency := ""
	if it.Price != nil && it.Price.Minor > 0 {
		minor, currency = it.Price.Minor, it.Price.Currency
	}
	var travellers []string
	if travellerIDs != nil {
		if travellers, err = s.travellersOf(ctx, workspaceID, travellerIDs); err != nil {
			return ServiceBooking{}, err
		}
	}
	key := serviceBookingKey(workspaceID, agentID, planID, itemID, minor, currency)
	b, err := s.serviceBooking(ctx, s.pool, workspaceID, key, false)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := s.pool.Exec(ctx, `INSERT INTO service_bookings (id, workspace_id, agent_id, plan_id, plan_item_id, provider_id, service_name, ref,
				kind, title, amount_minor, currency, funding, idempotency_key, status, traveller_ids)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16) ON CONFLICT (workspace_id, idempotency_key) DO NOTHING`,
			"sbk_"+strings.ReplaceAll(uuid.NewString(), "-", ""), workspaceID, agentID, planID, itemID, it.Service, conn.Service.Name, it.Ref,
			it.Kind, it.Title, minor, currency, FundingTest, key, BookingAsked, append([]string{}, travellers...)); err != nil {
			return ServiceBooking{}, fmt.Errorf("economy: service booking: %w", err)
		}
		b, err = s.serviceBooking(ctx, s.pool, workspaceID, key, false)
	}
	if err != nil {
		return ServiceBooking{}, fmt.Errorf("economy: service booking: %w", err)
	}
	if travellers != nil && !slices.Equal(travellers, b.travellerIDs) {
		// Who it is for changes only before the rules judge it, or after a try that failed (judged again): never while
		// the owner is asked to approve it, nor once the money is held, so an approval covers the travellers it was
		// asked for.
		tag, err := s.pool.Exec(ctx, `UPDATE service_bookings SET traveller_ids = $2, updated_at = now() WHERE id = $1 AND status IN ($3, $4)`,
			b.ID, travellers, BookingAsked, BookingFailed)
		if err != nil {
			return ServiceBooking{}, fmt.Errorf("economy: service booking: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return b, fmt.Errorf("%w: this booking is %s for the travellers it was first asked for; ask again with the same travellers",
				ErrServiceBooking, b.Status)
		}
		b.travellerIDs = travellers
	}
	switch b.Status {
	case BookingBooked:
		if !b.paid { // the service booked it and its payment has not posted yet: posted again now
			return s.postServiceBooking(ctx, b)
		}
		return b, nil
	case BookingAsked, BookingAwaitingApproval, BookingFailed:
		if err := s.checkTickets(ctx, b); err != nil { // B69.8: before any money is held
			return b, err
		}
		over := minor > 0 && (currency != conn.Currency || minor > conn.LimitMinor)
		if err := s.holdServiceBooking(ctx, b, over); err != nil {
			if got, rerr := s.serviceBooking(ctx, s.pool, workspaceID, key, false); rerr == nil {
				b = got
			}
			return b, err
		}
	}
	b, err = s.bookHeld(context.WithoutCancel(ctx), workspaceID, key)
	if err == nil && b.Status == BookingBooked {
		// B69.11: once the plan is booked, what its pot did not use goes back; the pots' sweep tries again if not now.
		if serr := s.settlePlanPot(context.WithoutCancel(ctx), workspaceID, planID); serr != nil {
			slog.Warn("economy: a booked plan's pot was not settled; the next sweep tries again", "plan_id", planID, "err", serr)
		}
	}
	return b, err
}

// holdServiceBooking lets the agent's rules judge b, checks the package guard under the plan's lock, and holds its
// price out of the agent's account; b is then booking. Above the rules or the service's limit (over), it files the
// approval and holds nothing.
func (s *DualTokenStore) holdServiceBooking(ctx context.Context, b ServiceBooking, over bool) error {
	minor, currency := b.amount()
	var from payingAccount
	var value int64
	attempt := b.attempt + 1
	b.attempt = attempt
	if minor > 0 {
		var err error
		if from, err = s.payingAccount(ctx, b.workspaceID, OutsidePayment{AgentID: b.agentID, Currency: currency}); err != nil {
			return err
		}
		if value, err = s.moneyValue(ctx, money.Op{Route: money.Route{Workspace: b.workspaceID}, Amount: money.Amount{Minor: minor, Asset: currency},
			Key: b.rulesRef()}); err != nil {
			return err
		}
		if s.screener == nil {
			return fmt.Errorf("%w: no screener is set, so no money moves out", partners.ErrScreeningUnavailable)
		}
		// B50.1: screened before the locks, as a payment out is.
		if err := s.screener.ScreenPayment(ctx, screening.Payment{WorkspaceID: b.workspaceID, ID: b.rulesRef(), Capability: CapabilityPaymentsOut,
			Direction: "out", Counterparty: b.ServiceName, AmountMinor: minor, Currency: currency, Funding: b.funding, Merchant: true}); err != nil {
			return err
		}
		fp := sha256.Sum256([]byte("service_book\x00" + b.ID))
		ctx = WithAgentRequest(ctx, AgentRequest{Payment: true, Fingerprint: hex.EncodeToString(fp[:]),
			Payee: Payee{Kind: "merchant", ID: "merchant:" + b.ServiceName, Name: b.ServiceName},
			Memo:  minorString(minor, currency) + " to book " + b.Title + " at " + b.ServiceName, AboveServiceLimit: over,
			PaidFrom: PaidFrom{Kind: "account", AccountID: from.id, Currency: currency, AmountMinor: minor, funding: b.funding}})
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("economy: service booking: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockAgent(ctx, tx, b.workspaceID, b.agentID); err != nil {
		return err
	}
	// The plan's lock: two bookings of one plan judge the package guard one after the other.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM plans WHERE id = $1 AND workspace_id = $2 FOR UPDATE`, b.PlanID, b.workspaceID); err != nil {
		return fmt.Errorf("economy: service booking: %w", err)
	}
	cur, err := s.serviceBooking(ctx, tx, b.workspaceID, b.key, true)
	if err != nil {
		return fmt.Errorf("economy: service booking: %w", err)
	}
	if cur.Status != BookingAsked && cur.Status != BookingAwaitingApproval && cur.Status != BookingFailed {
		return nil // held at the same moment by the same ask
	}
	if err := s.packageGuard(ctx, tx, b); err != nil {
		return err
	}
	var hold, planApproval, pot string
	if minor > 0 {
		// B69.9: the owner's signed plan approval covers it, under the plan's lock, so the sum booked under it is read once.
		cover, err := s.planCover(ctx, tx, cur)
		if err != nil {
			return err
		}
		if cover != nil {
			req := agentRequestFrom(ctx)
			req.Approved, req.AboveServiceLimit, req.plan = true, false, cover
			ctx, planApproval = WithAgentRequest(ctx, req), cover.shown.ApprovalID
			// B69.11: the owner's yes moves the plan's pot, every share once, and the plan's bookings pay from it.
			if pot, err = s.movePlanPotTx(ctx, tx, b.workspaceID, b.agentID, b.PlanID, currency); err != nil {
				return err
			}
		}
		payFrom := cmp.Or(pot, from.id)
		if _, err := tx.Exec(ctx, `SELECT 1 FROM money_accounts WHERE id = ANY($1) ORDER BY id FOR UPDATE`, []string{from.companyID, from.id, payFrom}); err != nil {
			return fmt.Errorf("economy: service booking: %w", err)
		}
		var held int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(balance_minor), 0)::bigint FROM money_account_balances WHERE account_id = $1 AND funding = $2`,
			payFrom, b.funding).Scan(&held); err != nil {
			return fmt.Errorf("economy: service booking: %w", err)
		}
		if held < minor {
			return fmt.Errorf("%w: the account holds %s of %s money, and this booking is %s", ErrAgentFunds,
				minorString(held, currency), b.funding, minorString(minor, currency))
		}
		if err := s.enforceAgentRules(ctx, tx, b.workspaceID, b.agentID, value, b.rulesRef()); err != nil {
			err = s.refusedMovement(ctx, tx, err)
			var need *ApprovalNeededError
			if errors.As(err, &need) && need.ApprovalID != "" {
				if _, uerr := s.pool.Exec(ctx, `UPDATE service_bookings SET status = $2, approval_id = $3, detail = '', updated_at = now()
					WHERE id = $1 AND status IN ($4, $2, $5)`, b.ID, BookingAwaitingApproval, need.ApprovalID, BookingAsked, BookingFailed); uerr != nil {
					return errors.Join(err, uerr)
				}
			}
			return err
		}
		if hold, err = holdAccount(ctx, tx, b.workspaceID, currency); err != nil {
			return err
		}
		if _, err := postMoneyTx(ctx, tx, MoneyEntry{WorkspaceID: b.workspaceID, Capability: CapabilityPaymentsOut, Kind: "service_booking_hold",
			IdempotencyKey: "service_hold:" + b.ID + ":" + strconv.Itoa(attempt), Funding: b.funding, Memo: b.Title + " at " + b.ServiceName,
			Postings: []MoneyPosting{{AccountID: payFrom, AmountMinor: -minor}, {AccountID: hold, AmountMinor: minor}}}, noPartnerPostings); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE service_bookings SET status = $2, attempt = $3, hold_account_id = $4, paid_from = $5, detail = '', updated_at = now(),
		plan_approval_id = $6, paid_from_pot = $7 WHERE id = $1`, b.ID, BookingBooking, attempt, hold, from.id, planApproval, pot); err != nil {
		return fmt.Errorf("economy: service booking: %w", err)
	}
	return tx.Commit(ctx)
}

// packageGuard refuses b when what Lens has booked of its plan, with b, would mix travel or a stay with any other
// item, unless b's service carries package protection.
func (s *DualTokenStore) packageGuard(ctx context.Context, tx pgx.Tx, b ServiceBooking) error {
	if s.serviceDoors.Protected(b.Service) {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT kind FROM service_bookings WHERE workspace_id = $1 AND plan_id = $2 AND id <> $3 AND status IN ($4, $5)`,
		b.workspaceID, b.PlanID, b.ID, BookingBooking, BookingBooked)
	if err != nil {
		return fmt.Errorf("economy: service booking: %w", err)
	}
	kinds, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("economy: service booking: %w", err)
	}
	kinds = append(kinds, b.Kind)
	if len(kinds) < 2 {
		return nil
	}
	for _, k := range kinds {
		if travelKinds[k] || stayKinds[k] {
			return ErrServicePackage
		}
	}
	return nil
}

// bookHeld asks the service to book the booking under key, whose money is held, and posts its payment once booked. A
// service that said no gets the hold back; one that did not answer leaves it held, to be asked again.
func (s *DualTokenStore) bookHeld(ctx context.Context, workspaceID, key string) (ServiceBooking, error) {
	b, err := s.serviceBooking(ctx, s.pool, workspaceID, key, false)
	if err != nil {
		return b, fmt.Errorf("economy: service booking: %w", err)
	}
	if b.Status != BookingBooking {
		return b, nil
	}
	req := partners.ServiceBookingRequest{Key: b.key, Ref: b.ref}
	if b.Price != nil {
		req.Price = &partners.Money{Minor: b.Price.Minor, Currency: b.Price.Currency}
	}
	var names []string // B69.8: the travellers' first names, for whose name each ticket is in
	if len(b.travellerIDs) > 0 {
		// B69.7: the only place travellers' details are opened, for this call to the service and nothing else.
		details, first, err := s.openTravellers(ctx, workspaceID, b.travellerIDs)
		switch {
		case errors.Is(err, ErrTravellerNotFound):
			return s.releaseServiceBooking(ctx, b, fmt.Errorf("%w: a traveller it was for is no longer kept", partners.ErrServiceBookingRefused))
		case err != nil:
			return b, err
		}
		if err := s.recordTravellerSends(ctx, b, first); err != nil {
			return b, err // nothing is sent that is not recorded; the money stays held, and asking again sends it
		}
		req.Travellers, names = details, first
	}
	got, err := s.serviceDoors.Book(ctx, b.Service, req)
	switch {
	case errors.Is(err, partners.ErrServiceUnavailable):
		return b, fmt.Errorf("%w: %s did not answer; the money stays held, and asking again books it once", ErrServiceBooking, b.ServiceName)
	case err != nil && len(req.Travellers) > 0:
		// What a service answers may carry back what it was sent: none of it is kept or shown.
		return s.releaseServiceBooking(ctx, b, errors.New(scrubTravellers(err.Error(), req.Travellers)))
	case err != nil:
		return s.releaseServiceBooking(ctx, b, err)
	}
	// B69.8: the code and tickets kept sealed, the item booked, and the plan booked once every chosen item is. Not kept,
	// the money stays held, and asking again asks the service again under the same key, which answers the same booking.
	if err := s.keepBooked(ctx, b, got, names); err != nil {
		return b, err
	}
	b.Status = BookingBooked
	return s.postServiceBooking(ctx, b)
}

// recordTravellerSends records, before the service is sent them, that b's travellers' details (names: their first
// names, in b.travellerIDs' order) go to b's service for b's plan.
func (s *DualTokenStore) recordTravellerSends(ctx context.Context, b ServiceBooking, names []string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("economy: travellers: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for i, id := range b.travellerIDs {
		if _, err := tx.Exec(ctx, `INSERT INTO traveller_sends (workspace_id, traveller_id, traveller_name, provider_id, service_name, plan_id,
				plan_title, booking_id)
			VALUES ($1, $2, $3, $4, $5, $6, COALESCE((SELECT title FROM plans WHERE id = $6 AND workspace_id = $1), ''), $7)
			ON CONFLICT (booking_id, traveller_id) DO UPDATE SET sent_at = now()`,
			b.workspaceID, id, names[i], b.Service, b.ServiceName, b.PlanID, b.ID); err != nil {
			return fmt.Errorf("economy: travellers: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("economy: travellers: %w", err)
	}
	return nil
}

// releaseServiceBooking gives back what b holds, because the service did not book it (why), and marks it failed.
func (s *DualTokenStore) releaseServiceBooking(ctx context.Context, b ServiceBooking, why error) (ServiceBooking, error) {
	detail := partners.CleanOutsideText(strings.TrimPrefix(why.Error(), partners.ErrServiceBookingRefused.Error()+": "), 200)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return b, fmt.Errorf("economy: service booking: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE service_bookings SET status = $2, detail = $3, updated_at = now() WHERE id = $1 AND status = $4`,
		b.ID, BookingFailed, detail, BookingBooking)
	if err != nil {
		return b, fmt.Errorf("economy: service booking: %w", err)
	}
	if minor, _ := b.amount(); tag.RowsAffected() > 0 && minor > 0 {
		if _, err := postMoneyTx(ctx, tx, MoneyEntry{WorkspaceID: b.workspaceID, Capability: CapabilityPaymentsOut, Kind: "service_booking_release",
			IdempotencyKey: "service_release:" + b.ID + ":" + strconv.Itoa(b.attempt), Funding: b.funding, Memo: b.Title + " at " + b.ServiceName,
			Postings: []MoneyPosting{{AccountID: b.holdAccountID, AmountMinor: -minor}, {AccountID: cmp.Or(b.paidFromPot, b.paidFrom), AmountMinor: minor}}}, noPartnerPostings); err != nil {
			return b, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return b, fmt.Errorf("economy: service booking: %w", err)
	}
	b.Status, b.Detail = BookingFailed, detail
	return b, fmt.Errorf("%w: %s did not book %s (%s); nothing was paid", ErrServiceBooking, b.ServiceName, b.Title, detail)
}

// postServiceBooking posts b's payment from its hold, once: the entry names the service. It is tried
// serviceBookingPostTries times under the same key; still not posted, b is flagged for an operator and posted again
// when it is next asked for.
func (s *DualTokenStore) postServiceBooking(ctx context.Context, b ServiceBooking) (ServiceBooking, error) {
	minor, currency := b.amount()
	var err error
	for try := 0; minor > 0 && try < serviceBookingPostTries; try++ {
		if err = s.postServiceBookingOnce(ctx, b, minor, currency); err == nil {
			break
		}
	}
	if err != nil {
		slog.Error("economy: a booked item's payment did not post; flagged for an operator", slog.String("booking_id", b.ID))
		if _, ferr := s.pool.Exec(ctx, `UPDATE service_bookings SET needs_operator = true, updated_at = now() WHERE id = $1`, b.ID); ferr != nil {
			return b, errors.Join(err, ferr)
		}
		return b, nil // booked: the agent is told so, and the payment is the operator's and the next ask's
	}
	if _, err := s.pool.Exec(ctx, `UPDATE service_bookings SET paid = true, needs_operator = false, updated_at = now() WHERE id = $1`, b.ID); err != nil {
		return b, fmt.Errorf("economy: service booking: %w", err)
	}
	b.paid = true
	return b, nil
}

func (s *DualTokenStore) postServiceBookingOnce(ctx context.Context, b ServiceBooking, minor int64, currency string) error {
	from, err := payingAccountOn(ctx, s.pool, b.workspaceID, OutsidePayment{AccountID: b.paidFrom, Currency: currency})
	if err != nil {
		return err
	}
	e := MoneyEntry{WorkspaceID: b.workspaceID, Capability: CapabilityPaymentsOut, Kind: "service_booking", IdempotencyKey: "service_pay:" + b.ID,
		Funding: b.funding, Memo: b.Title + " at " + b.ServiceName, Counterparty: b.ServiceName, merchant: true,
		Postings: []MoneyPosting{{AccountID: b.holdAccountID, AmountMinor: -minor}, {AccountID: from.partnerID, AmountMinor: minor}}}
	screened := s.screenBefore(ctx, firstScreening{e, []MoneyPosting{{AmountMinor: minor, Currency: currency}}})
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := postMoneyTx(ctx, tx, e, screened); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
