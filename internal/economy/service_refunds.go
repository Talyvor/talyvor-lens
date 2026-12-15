package economy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/partners"
)

// service_refunds.go — B69.12: A LATER REFUND GOES BACK TO THE PEOPLE WHO PAID, IN THE SAME SHARES.
//
// When a service refunds part or all of an item it booked (ServiceRefunded; in Sandbox the test service's refund,
// TestServiceRefund), the money comes back from the service into the account the booking was paid from.
//
// PAID FROM A PLAN'S POT (B69.11). It comes back into the plan's account and goes straight out to each person who paid
// for that item, in proportion to what they paid for it: their share of the pot, or, split by item, their part of that
// item. Each person's return rounds down, and what the rounding leaves goes to the owner's own account, recorded on the
// refund: nothing is created, and nothing goes to anyone who did not pay for the item. Each return is one payment from
// the owner to the person, screened as a payment to a person is, with its receipt as a line in the pot's group drawn
// from Lens's record.
//
// PAID BY THE OWNER ALONE. It comes back to the agent's account the booking was paid from.
//
// ONCE. A refund is taken once per the service's own id for it, under the booking's lock: a callback sent again
// answers the refund as it was and moves nothing more. Each payment's key holds the refund, the payer and the amount.
// Together a booking's refunds never come to more than was paid for it. Sandbox only, on test money.

// ErrServiceRefund is a refund Lens cannot take: for an item not booked and paid, in another currency, for more than
// was paid, or a refund id the service already used for another amount.
var ErrServiceRefund = errors.New("economy: the service's refund")

// PlanLineRefund is the line a refund's return to one person makes in the pot's group.
const PlanLineRefund = "plan_refund"

// ServiceRefund is a refund a service made for a booking, as its owner reads it.
type ServiceRefund struct {
	ID             string                `json:"id"`
	BookingID      string                `json:"booking_id"`
	PlanID         string                `json:"plan_id"`
	Title          string                `json:"title"`   // the item's
	Service        string                `json:"service"` // the service's name
	Amount         partners.Money        `json:"amount"`
	To             string                `json:"to"`                // "payers": back to the people who paid, in the same shares; "agent": to the agent's account
	Returns        []ServiceRefundReturn `json:"returns,omitempty"` // to the payers
	RemainderMinor int64                 `json:"remainder_minor,omitempty"`
	CreatedAt      time.Time             `json:"created_at"`
}

// ServiceRefundReturn is what one person who paid was given back of a refund.
type ServiceRefundReturn struct {
	Person      string `json:"person"` // their chat profile's id
	Name        string `json:"name"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
}

// The two places a refund goes.
const (
	RefundToPayers = "payers"
	RefundToAgent  = "agent"
)

// TestServiceRefund has the Sandbox test service refund amount of booking bookingID of workspaceID's plan planID, as
// its refund callback would, and takes it as ServiceRefunded does. The same amount asked again is the same refund.
func (s *DualTokenStore) TestServiceRefund(ctx context.Context, workspaceID, planID, bookingID string, amount partners.Money) (ServiceRefund, bool, error) {
	if s.serviceDoors == nil {
		return ServiceRefund{}, false, fmt.Errorf("%w: no service books yet", ErrServiceNotYet)
	}
	b, err := scanServiceBooking(s.pool.QueryRow(ctx, `SELECT `+serviceBookingCols+` FROM service_bookings WHERE id = $1 AND workspace_id = $2 AND plan_id = $3`,
		bookingID, workspaceID, planID))
	if errors.Is(err, pgx.ErrNoRows) {
		return ServiceRefund{}, false, ErrBookingNotFound
	}
	if err != nil {
		return ServiceRefund{}, false, fmt.Errorf("economy: the service's refund: %w", err)
	}
	amount.Currency = strings.ToUpper(strings.TrimSpace(amount.Currency))
	if err := b.refundable(amount); err != nil {
		return ServiceRefund{}, false, err
	}
	got, err := s.serviceDoors.Refund(ctx, b.Service, b.key, amount)
	if err != nil {
		return ServiceRefund{}, false, err
	}
	return s.ServiceRefunded(ctx, workspaceID, bookingID, got)
}

// refundable says whether b takes a refund of amount at all: booked, paid, on test money, in its own currency.
func (b ServiceBooking) refundable(amount partners.Money) error {
	minor, currency := b.amount()
	switch {
	case b.Status != BookingBooked || !b.paid || minor <= 0:
		return fmt.Errorf("%w: only an item booked and paid for is refunded", ErrServiceRefund)
	case b.funding != FundingTest:
		return fmt.Errorf("%w: refunds at a live service wait for a live service and the launch partner", ErrServiceNotYet)
	case amount.Minor <= 0 || amount.Currency != currency:
		return fmt.Errorf("%w: a refund of %s is an amount in %s", ErrServiceRefund, b.Title, currency)
	case amount.Minor > minor:
		return fmt.Errorf("%w: %s was booked for %s", ErrServiceRefund, b.Title, Money(minor, currency))
	}
	return nil
}

const (
	serviceBookingByIDQuery       = `SELECT ` + serviceBookingCols + ` FROM service_bookings WHERE id = $1 AND workspace_id = $2`
	serviceBookingByIDLockedQuery = serviceBookingByIDQuery + ` FOR UPDATE`
)

// ServiceRefunded takes the refund in, from the service that booked workspaceID's booking bookingID, once per its
// refund id, as this file says. It answers the refund, and replayed true when the service had sent it before.
func (s *DualTokenStore) ServiceRefunded(ctx context.Context, workspaceID, bookingID string, in partners.ServiceRefund) (ServiceRefund, bool, error) {
	in.Amount.Currency = strings.ToUpper(strings.TrimSpace(in.Amount.Currency))
	if strings.TrimSpace(in.RefundID) == "" {
		return ServiceRefund{}, false, fmt.Errorf("%w: a refund carries the service's id for it", ErrServiceRefund)
	}
	b, err := scanServiceBooking(s.pool.QueryRow(ctx, serviceBookingByIDQuery, bookingID, workspaceID))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && in.Key != b.key) {
		return ServiceRefund{}, false, ErrBookingNotFound
	}
	if err != nil {
		return ServiceRefund{}, false, fmt.Errorf("economy: the service's refund: %w", err)
	}
	if prev, err := s.serviceRefundOf(ctx, s.pool, b.ID, in.RefundID); err == nil {
		return prev.replayed(in)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return ServiceRefund{}, false, err
	}
	if err := b.refundable(in.Amount); err != nil {
		return ServiceRefund{}, false, err
	}
	minor, currency := in.Amount.Minor, in.Amount.Currency
	from, err := payingAccountOn(ctx, s.pool, workspaceID, OutsidePayment{AccountID: b.paidFrom, Currency: currency})
	if err != nil {
		return ServiceRefund{}, false, err
	}
	to := b.paidFrom
	if b.paidFromPot != "" {
		to = b.paidFromPot
	}
	// Money in from the service, screened before the transaction as money through a partner is.
	e := MoneyEntry{WorkspaceID: workspaceID, Capability: CapabilityPaymentsOut, Kind: "service_refund",
		IdempotencyKey: "service_refund:" + b.ID + ":" + in.RefundID + ":" + strconv.FormatInt(minor, 10), Funding: b.funding,
		Memo: "Refund: " + b.Title + " at " + b.ServiceName, Counterparty: b.ServiceName,
		Postings: []MoneyPosting{{AccountID: from.partnerID, AmountMinor: -minor}, {AccountID: to, AmountMinor: minor}}}
	screened := s.screenBefore(ctx, firstScreening{e, []MoneyPosting{{AmountMinor: -minor, Currency: currency}}})

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ServiceRefund{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The plan's lock, then the booking's: a refund, a booking and the pot's closing of one plan go one after the other.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM plans WHERE id = $1 AND workspace_id = $2 FOR UPDATE`, b.PlanID, workspaceID); err != nil {
		return ServiceRefund{}, false, fmt.Errorf("economy: the service's refund: %w", err)
	}
	if b, err = scanServiceBooking(tx.QueryRow(ctx, serviceBookingByIDLockedQuery, bookingID, workspaceID)); err != nil {
		return ServiceRefund{}, false, fmt.Errorf("economy: the service's refund: %w", err)
	}
	if prev, err := s.serviceRefundOf(ctx, tx, b.ID, in.RefundID); err == nil {
		return prev.replayed(in) // taken while this one was screened
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return ServiceRefund{}, false, err
	}
	var before int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(amount_minor), 0)::bigint FROM service_refunds WHERE booking_id = $1`, b.ID).Scan(&before); err != nil {
		return ServiceRefund{}, false, fmt.Errorf("economy: the service's refund: %w", err)
	}
	if paid, _ := b.amount(); before+minor > paid {
		return ServiceRefund{}, false, fmt.Errorf("%w: %s was booked for %s, and %s of it is refunded already", ErrServiceRefund, b.Title,
			Money(paid, currency), Money(before, currency))
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM money_accounts WHERE id = $1 FOR UPDATE`, to); err != nil {
		return ServiceRefund{}, false, fmt.Errorf("economy: the service's refund: %w", err)
	}
	in1, err := postMoneyTx(ctx, tx, e, screened)
	if err != nil {
		return ServiceRefund{}, false, err
	}
	id := "srf_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	var potID *string
	var pot PlanPot
	if b.paidFromPot != "" {
		if pot, err = scanPlanPot(tx.QueryRow(ctx, `SELECT `+planPotCols+` FROM plan_pots p JOIN plans pl ON pl.id = p.plan_id
			WHERE p.account_id = $1 AND p.workspace_id = $2 FOR UPDATE OF p`, b.paidFromPot, workspaceID)); err != nil {
			return ServiceRefund{}, false, fmt.Errorf("economy: the service's refund: %w", err)
		}
		potID = &pot.ID
	}
	if _, err := tx.Exec(ctx, `INSERT INTO service_refunds (id, workspace_id, booking_id, refund_ref, amount_minor, currency, entry_id, pot_id, to_account_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, id, workspaceID, b.ID, in.RefundID, minor, currency, in1.ID, potID, to); err != nil {
		return ServiceRefund{}, false, fmt.Errorf("economy: the service's refund: %w", err)
	}
	if potID != nil {
		if err := s.refundToPayersTx(ctx, tx, pot, b, id, minor); err != nil {
			return ServiceRefund{}, false, err
		}
	}
	out, err := s.serviceRefundOf(ctx, tx, b.ID, in.RefundID)
	if err != nil {
		return ServiceRefund{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ServiceRefund{}, false, err
	}
	return out, false, nil
}

// refundToPayersTx gives refund refundID's minor, now in pot's account, back to the people who paid for b's item, in
// the same shares, with a receipt line for each in the pot's group.
func (s *DualTokenStore) refundToPayersTx(ctx context.Context, tx pgx.Tx, pot PlanPot, b ServiceBooking, refundID string, minor int64) error {
	if err := pot.withShares(ctx, tx, "", true); err != nil {
		return err
	}
	// Split by item, what each paid for this item; otherwise (or a pot split before parts were kept) their share.
	weight := func(sh PlanPotShare) int64 { return sh.AmountMinor }
	if pot.Split == PlanSplitByItem {
		for _, sh := range pot.Shares {
			if len(sh.itemParts) > 0 {
				weight = func(sh PlanPotShare) int64 { return sh.itemParts[b.ItemID] }
				break
			}
		}
	}
	returns, rest, remainder, err := s.returnByShareTx(ctx, tx, pot, pot.accountID, minor, weight, potGiveBack{
		kind: "service_refund_return", memo: "Refund for " + b.Title + ", your share",
		key: func(sh PlanPotShare, back int64) string {
			return "service_refund_return:" + refundID + ":" + sh.userID + ":" + strconv.FormatInt(back, 10)
		},
		remainderKind: "service_refund_remainder", remainderKey: "service_refund_remainder:" + refundID,
		remainderMemo: "What is left of the refund for " + b.Title + " after rounding"})
	if err != nil {
		return err
	}
	refund := &partners.Money{Minor: minor, Currency: pot.Currency}
	for _, r := range returns {
		if _, err := tx.Exec(ctx, `INSERT INTO service_refund_returns (refund_id, user_id, workspace_id, payer_workspace_id, amount_minor, currency, entry_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, refundID, r.share.userID, pot.workspaceID, r.share.payerWS, r.minor, pot.Currency, r.entryID); err != nil {
			return fmt.Errorf("economy: the service's refund: %w", err)
		}
		detail, err := json.Marshal(ChatGroupPlanLine{ID: pot.PlanID, Title: pot.Title, Item: b.Title, RefundID: refundID, Refund: refund,
			Back: &partners.Money{Minor: r.minor, Currency: pot.Currency}})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO chat_group_events (group_id, seq, kind, actor_id, subject_id, plan_id, detail)
			SELECT group_id, last_seq, $2, NULL, $3, $4, $5 FROM chat_groups WHERE group_id = $1`,
			pot.group, PlanLineRefund, r.share.userID, pot.PlanID, string(detail)); err != nil {
			return fmt.Errorf("economy: the service's refund: %w", err)
		}
	}
	if rest > 0 {
		if _, err := tx.Exec(ctx, `UPDATE service_refunds SET remainder_minor = $2, remainder_entry_id = $3 WHERE id = $1`, refundID, rest, remainder); err != nil {
			return fmt.Errorf("economy: the service's refund: %w", err)
		}
	}
	return nil
}

// replayed answers a refund the service sent again: the same amount is the same refund, and moves nothing more.
func (r ServiceRefund) replayed(in partners.ServiceRefund) (ServiceRefund, bool, error) {
	if r.Amount != in.Amount {
		return ServiceRefund{}, false, fmt.Errorf("%w: the service's refund %s was for %s", ErrServiceRefund, in.RefundID, Money(r.Amount.Minor, r.Amount.Currency))
	}
	return r, true, nil
}

// serviceRefundOf reads booking bookingID's refund under the service's id ref, and what went back to whom.
// pgx.ErrNoRows when there is none.
func (s *DualTokenStore) serviceRefundOf(ctx context.Context, q pgxDB, bookingID, ref string) (ServiceRefund, error) {
	var r ServiceRefund
	var pot *string
	err := q.QueryRow(ctx, `SELECT r.id, r.booking_id, b.plan_id, b.title, b.service_name, r.amount_minor, r.currency, r.pot_id, r.remainder_minor, r.created_at
		FROM service_refunds r JOIN service_bookings b ON b.id = r.booking_id WHERE r.booking_id = $1 AND r.refund_ref = $2`, bookingID, ref).
		Scan(&r.ID, &r.BookingID, &r.PlanID, &r.Title, &r.Service, &r.Amount.Minor, &r.Amount.Currency, &pot, &r.RemainderMinor, &r.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, err
	}
	if err != nil {
		return r, fmt.Errorf("economy: the service's refund: %w", err)
	}
	r.To = RefundToAgent
	if pot == nil {
		return r, nil
	}
	r.To = RefundToPayers
	rows, err := q.Query(ctx, `SELECT COALESCE(cp.id, ''), COALESCE(cp.name, ''), x.amount_minor, x.currency FROM service_refund_returns x
		LEFT JOIN chat_profiles cp ON cp.user_id = x.user_id JOIN plan_pot_shares s ON s.pot_id = $2 AND s.user_id = x.user_id
		WHERE x.refund_id = $1 ORDER BY s.position`, r.ID, *pot)
	if err != nil {
		return r, fmt.Errorf("economy: the service's refund: %w", err)
	}
	if r.Returns, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (ServiceRefundReturn, error) {
		var x ServiceRefundReturn
		return x, row.Scan(&x.Person, &x.Name, &x.AmountMinor, &x.Currency)
	}); err != nil {
		return r, fmt.Errorf("economy: the service's refund: %w", err)
	}
	return r, nil
}
