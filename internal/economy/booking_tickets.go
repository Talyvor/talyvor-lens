package economy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/partners"
)

// booking_tickets.go — B69.8: TICKETS AND BOOKING CODES KEPT IN THE PLAN, AND THE BOOKED PLAN IN THE THREAD.
//
// A booked item keeps the service's booking code and the ticket files it issued, sealed under LENS_PROVIDER_SECRET_KEK
// (internal/envelope, the travellers' keyring), each bound to its workspace and its booking. Only the owner, signed in,
// reads them (PlanBookings, BookingTicket): never a public page, never an agent's tool result, never the thread. An
// agent sees its item's state "booked" and nothing more. Without the keyring nothing books, since a code could not be
// kept.
//
// THE BOOKED PLAN. When the service books an item, in one transaction: the code and tickets are kept, the item turns
// "booked", and the plan turns "booked" once every chosen item is. The thread (B68.4) shows each booking as a card
// naming the service and the plan, drawn from Lens's record; a priced one has its receipt naming the service too.
//
// TICKETS IN NAMED PEOPLE'S NAMES. An item that is a ticket (an event) is booked only for travellers the owner keeps
// (B69.7), one ticket each, and only up to the seller's limit for one buyer as its search answered it; a seller that
// named no limit sells Lens no tickets. Both are checked before any money is held.

var (
	// ErrBookingNoCustody: booking codes and tickets are sealed under LENS_PROVIDER_SECRET_KEK, and it is not set.
	ErrBookingNoCustody = errors.New("economy: bookings cannot be kept here yet: LENS_PROVIDER_SECRET_KEK is not set")
	ErrBookingNotFound  = errors.New("economy: no such booking or ticket")
)

// ticketKinds are the kinds of item that are tickets: bought only in named people's names, up to the seller's limit.
var ticketKinds = map[string]bool{"events": true}

// ThreadItemBooking is an item of a plan the service booked (B69.8), drawn from Lens's record of the booking.
const ThreadItemBooking = "booking"

func bookingCodeAAD(workspaceID, bookingID string) []byte {
	return []byte(workspaceID + "|booking_code|" + bookingID)
}

func bookingTicketAAD(workspaceID, bookingID, ticketID string) []byte {
	return []byte(workspaceID + "|booking_ticket|" + bookingID + "|" + ticketID)
}

// checkTickets refuses b, before any money is held, when it is a ticket not named for people the owner keeps, or for
// more of them than the seller sells to one buyer.
func (s *DualTokenStore) checkTickets(ctx context.Context, b ServiceBooking) error {
	if !ticketKinds[b.Kind] {
		return nil
	}
	if len(b.travellerIDs) == 0 {
		return fmt.Errorf("%w: tickets are bought only in named people's names: name who goes, by id, from travellers_list", ErrServiceBooking)
	}
	var limit int
	err := s.pool.QueryRow(ctx, `SELECT COALESCE((option->>'ticket_limit')::int, 0) FROM service_search_options
		WHERE workspace_id = $1 AND agent_id = $2 AND provider_id = $3 AND ref = $4`, b.workspaceID, b.agentID, b.Service, b.ref).Scan(&limit)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("economy: service booking: %w", err)
	}
	switch {
	case limit < 1:
		return fmt.Errorf("%w: %s named no limit to the tickets one buyer may have, so none are bought", ErrServiceBooking, b.ServiceName)
	case len(b.travellerIDs) > limit:
		return fmt.Errorf("%w: %s sells at most %d tickets to one buyer, and this names %d people", ErrServiceBooking, b.ServiceName, limit,
			len(b.travellerIDs))
	}
	return nil
}

// keepBooked records, in one transaction, that the service booked b with got: its code and tickets sealed (names are
// the first names of b's travellers, in order), the item booked, and the plan booked once every chosen item is.
func (s *DualTokenStore) keepBooked(ctx context.Context, b ServiceBooking, got partners.ServiceBooking, names []string) error {
	codeSealed, err := s.sealJSON([]byte(got.Code), bookingCodeAAD(b.workspaceID, b.ID))
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("economy: service booking: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE service_bookings SET status = $2, booking_code = '', code_sealed = $3, booked_at = now(), updated_at = now()
		WHERE id = $1 AND status = $4`, b.ID, BookingBooked, codeSealed, BookingBooking)
	if err != nil {
		return fmt.Errorf("economy: service booking: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return tx.Commit(ctx) // booked at the same moment by the same ask
	}
	for _, t := range got.Tickets {
		id := "tkt_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		sealed, err := s.sealJSON(t.Data, bookingTicketAAD(b.workspaceID, b.ID, id))
		if err != nil {
			return err
		}
		holder := ""
		if t.Traveller < len(names) {
			holder = names[t.Traveller]
		}
		if _, err := tx.Exec(ctx, `INSERT INTO booking_tickets (id, workspace_id, booking_id, holder, file_name, content_type, size_bytes, file_sealed)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, id, b.workspaceID, b.ID, holder, t.FileName, t.ContentType, len(t.Data), sealed); err != nil {
			return fmt.Errorf("economy: service booking: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE plan_items SET state = $4 WHERE id = $1 AND plan_id = $2 AND workspace_id = $3`,
		b.ItemID, b.PlanID, b.workspaceID, PlanItemBooked); err != nil {
		return fmt.Errorf("economy: service booking: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE plans SET status = 'booked', updated_at = now() WHERE id = $1 AND workspace_id = $2 AND status IN ('draft', 'shared')
		AND NOT EXISTS (SELECT 1 FROM plan_items WHERE plan_id = $1 AND workspace_id = $2 AND state = $3)`,
		b.PlanID, b.workspaceID, PlanItemChosen); err != nil {
		return fmt.Errorf("economy: service booking: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("economy: service booking: %w", err)
	}
	return nil
}

// sealJSON seals plain under the bookings' keyring, as JSON text for a JSONB column.
func (s *DualTokenStore) sealJSON(plain, aad []byte) (string, error) {
	if s.travellerRing == nil {
		return "", ErrBookingNoCustody
	}
	sealed, err := s.travellerRing.Seal(plain, aad)
	if err != nil {
		return "", fmt.Errorf("economy: service booking: %w", err)
	}
	raw, err := json.Marshal(sealed)
	return string(raw), err
}

// openJSON opens raw, sealed by sealJSON under aad.
func (s *DualTokenStore) openJSON(raw []byte, aad []byte) ([]byte, error) {
	if s.travellerRing == nil {
		return nil, ErrBookingNoCustody
	}
	var sealed envelope.Sealed
	if err := json.Unmarshal(raw, &sealed); err != nil {
		return nil, fmt.Errorf("economy: service booking: %w", err)
	}
	var out []byte
	err := s.travellerRing.Use(sealed, aad, func(pt []byte) error { out = append([]byte{}, pt...); return nil })
	return out, err
}

// BookingTicket is one ticket of a booking, as the owner reads it: whose name it is in (the first name), and its file's
// name, type and size.
type BookingTicket struct {
	ID          string    `json:"id"`
	Holder      string    `json:"holder"`
	FileName    string    `json:"file_name"`
	ContentType string    `json:"content_type"`
	Size        int       `json:"size"`
	CreatedAt   time.Time `json:"created_at"`
}

// PlanBooking is one booked item of a plan as its owner reads it: the service's booking code and the tickets.
type PlanBooking struct {
	ID          string          `json:"id"`
	ItemID      string          `json:"item_id"`
	Service     string          `json:"service"`
	ServiceName string          `json:"service_name"`
	Kind        string          `json:"kind"`
	Title       string          `json:"title"`
	Price       *partners.Money `json:"price"`
	BookingCode string          `json:"booking_code"`
	Tickets     []BookingTicket `json:"tickets"`
	Test        bool            `json:"test"`
	BookedAt    time.Time       `json:"booked_at"`
}

// PlanBookings reads every booked item of workspaceID's plan planID with its booking code and tickets: for the owner
// only. ErrPlanNotFound when the plan is not workspaceID's.
func (s *DualTokenStore) PlanBookings(ctx context.Context, workspaceID, planID string) ([]PlanBooking, error) {
	if _, err := s.GetPlan(ctx, workspaceID, planID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT id, plan_item_id::text, provider_id, service_name, kind, title, amount_minor, currency, funding,
			booking_code, code_sealed, COALESCE(booked_at, updated_at)
		FROM service_bookings WHERE workspace_id = $1 AND plan_id = $2 AND status = $3 ORDER BY booked_at, id`, workspaceID, planID, BookingBooked)
	if err != nil {
		return nil, fmt.Errorf("economy: plan bookings: %w", err)
	}
	type row struct {
		PlanBooking
		legacy string
		sealed []byte
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var b row
		var minor int64
		var currency, funding string
		err := r.Scan(&b.ID, &b.ItemID, &b.Service, &b.ServiceName, &b.Kind, &b.Title, &minor, &currency, &funding, &b.legacy, &b.sealed, &b.BookedAt)
		if minor > 0 {
			b.Price = &partners.Money{Minor: minor, Currency: currency}
		}
		b.Test = funding == FundingTest
		return b, err
	})
	if err != nil {
		return nil, fmt.Errorf("economy: plan bookings: %w", err)
	}
	out := make([]PlanBooking, 0, len(got))
	for _, b := range got {
		code := []byte(b.legacy)
		if b.sealed != nil {
			if code, err = s.openJSON(b.sealed, bookingCodeAAD(workspaceID, b.ID)); err != nil {
				return nil, err
			}
		}
		b.BookingCode = string(code)
		if b.Tickets, err = s.bookingTickets(ctx, workspaceID, b.ID); err != nil {
			return nil, err
		}
		out = append(out, b.PlanBooking)
	}
	return out, nil
}

func (s *DualTokenStore) bookingTickets(ctx context.Context, workspaceID, bookingID string) ([]BookingTicket, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, holder, file_name, content_type, size_bytes, created_at FROM booking_tickets
		WHERE workspace_id = $1 AND booking_id = $2 ORDER BY created_at, id`, workspaceID, bookingID)
	if err != nil {
		return nil, fmt.Errorf("economy: tickets: %w", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[BookingTicket])
	if err != nil {
		return nil, fmt.Errorf("economy: tickets: %w", err)
	}
	if out == nil {
		out = []BookingTicket{}
	}
	return out, nil
}

// OpenBookingTicket opens ticket ticketID of booking bookingID of workspaceID's plan planID: for the owner only.
func (s *DualTokenStore) OpenBookingTicket(ctx context.Context, workspaceID, planID, bookingID, ticketID string) (BookingTicket, []byte, error) {
	var t BookingTicket
	var sealed []byte
	err := s.pool.QueryRow(ctx, `SELECT t.id, t.holder, t.file_name, t.content_type, t.size_bytes, t.created_at, t.file_sealed
		FROM booking_tickets t JOIN service_bookings b ON b.id = t.booking_id AND b.workspace_id = t.workspace_id
		WHERE t.workspace_id = $1 AND b.plan_id = $2 AND t.booking_id = $3 AND t.id = $4`, workspaceID, planID, bookingID, ticketID).
		Scan(&t.ID, &t.Holder, &t.FileName, &t.ContentType, &t.Size, &t.CreatedAt, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, nil, ErrBookingNotFound
	}
	if err != nil {
		return t, nil, fmt.Errorf("economy: ticket: %w", err)
	}
	data, err := s.openJSON(sealed, bookingTicketAAD(workspaceID, bookingID, ticketID))
	return t, data, err
}

// SealBookingCodes seals every booking code kept in the clear before B69.8, and clears it; it answers how many.
func (s *DualTokenStore) SealBookingCodes(ctx context.Context) (int, error) {
	if s.travellerRing == nil {
		return 0, ErrBookingNoCustody
	}
	rows, err := s.pool.Query(ctx, `SELECT workspace_id, id, booking_code FROM service_bookings WHERE booking_code <> '' AND code_sealed IS NULL`)
	if err != nil {
		return 0, fmt.Errorf("economy: seal booking codes: %w", err)
	}
	type legacy struct{ ws, id, code string }
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (legacy, error) {
		var l legacy
		return l, r.Scan(&l.ws, &l.id, &l.code)
	})
	if err != nil {
		return 0, fmt.Errorf("economy: seal booking codes: %w", err)
	}
	n := 0
	for _, l := range got {
		sealed, err := s.sealJSON([]byte(l.code), bookingCodeAAD(l.ws, l.id))
		if err != nil {
			return n, err
		}
		tag, err := s.pool.Exec(ctx, `UPDATE service_bookings SET code_sealed = $2, booking_code = '' WHERE id = $1 AND booking_code = $3 AND code_sealed IS NULL`,
			l.id, sealed, l.code)
		if err != nil {
			return n, fmt.Errorf("economy: seal booking codes: %w", err)
		}
		n += int(tag.RowsAffected())
	}
	if n > 0 {
		slog.Info("economy: booking codes sealed", slog.Int("count", n))
	}
	return n, nil
}

// ThreadBooking is a booking in the agent's thread: the item, the service that booked it, and the plan, booked once
// every chosen item is. It never holds the booking code or a ticket.
type ThreadBooking struct {
	BookingID   string          `json:"booking_id"`
	PlanID      string          `json:"plan_id"`
	PlanTitle   string          `json:"plan_title"`
	PlanStatus  string          `json:"plan_status"`
	ItemID      string          `json:"item_id"`
	Service     string          `json:"service"`
	ServiceName string          `json:"service_name"`
	Kind        string          `json:"kind"`
	Title       string          `json:"title"`
	Price       *partners.Money `json:"price"`
	Tickets     int             `json:"tickets"`
	Test        bool            `json:"test"`
}

// timelineBookings reads the agent's bookings the service booked, each where it was booked.
func (s *DualTokenStore) timelineBookings(ctx context.Context, workspaceID, agentID string, k timelineKey, n int) ([]ThreadItem, error) {
	rows, err := s.pool.Query(ctx, `SELECT b.id, b.booked_at, b.plan_id, COALESCE(p.title, ''), COALESCE(p.status, ''), b.plan_item_id::text,
			b.provider_id, b.service_name, b.kind, b.title, b.amount_minor, b.currency, b.funding,
			(SELECT count(*) FROM booking_tickets t WHERE t.workspace_id = b.workspace_id AND t.booking_id = b.id)::int
		FROM service_bookings b LEFT JOIN plans p ON p.id = b.plan_id AND p.workspace_id = b.workspace_id
		WHERE b.workspace_id = $1 AND b.agent_id = $2 AND b.status = 'booked' AND b.booked_at IS NOT NULL
		  AND (b.booked_at < $3 OR (b.booked_at = $3 AND ($5::int > 0 OR ($5::int = 0 AND b.id < $6))))
		ORDER BY b.booked_at DESC, b.id DESC LIMIT $4`, k.args(timelineBookings, workspaceID, agentID, n)...)
	if err != nil {
		return nil, fmt.Errorf("economy: thread bookings: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ThreadItem, error) {
		var b ThreadBooking
		var at time.Time
		var minor int64
		var currency, funding string
		err := row.Scan(&b.BookingID, &at, &b.PlanID, &b.PlanTitle, &b.PlanStatus, &b.ItemID, &b.Service, &b.ServiceName, &b.Kind, &b.Title,
			&minor, &currency, &funding, &b.Tickets)
		if minor > 0 {
			b.Price = &partners.Money{Minor: minor, Currency: currency}
		}
		b.Test = funding == FundingTest
		return ThreadItem{Kind: ThreadItemBooking, At: at, About: b.PlanID, Booking: &b, source: timelineBookings, sourceID: b.BookingID}, err
	})
}
