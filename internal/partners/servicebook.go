package partners

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
)

// servicebook.go — B69.6: BOOK ONE ITEM THROUGH A SERVICE'S DOOR.
//
// A door that books is a ServiceBooker as well as a ServiceSearcher. Lens asks it to book one reference its search
// answered, at the price the plan holds, under Lens's own idempotency key: the same key asked again is the same
// booking, never a second one. The Sandbox test service books with no network. A door that searches but does not book
// answers ErrServiceNotYet.

// ErrServiceBookingRefused is a service that said no: the item is gone, or its price is no longer the one asked.
// Nothing was booked, so Lens gives back what it held.
var ErrServiceBookingRefused = errors.New("partners: the service did not book it")

// ServiceBookingRequest is one item to book: its reference at the service, the full price Lens holds for it (nil: the
// service gave no full price, "Pay there"), Lens's key for this booking, and the travellers it is for (B69.7), opened
// from Lens's locked store for this call only.
type ServiceBookingRequest struct {
	Key        string             `json:"key"`
	Ref        string             `json:"ref"`
	Price      *Money             `json:"price"`
	Travellers []TravellerDetails `json:"travellers,omitempty"`
}

// TravellerDetails is one traveller as a service needs them to book (B69.7): the name as on the passport, the date of
// birth, the nationality, the passport and the loyalty numbers. They travel only from Lens's locked store to the
// service. Printed with fmt or logged with slog, a TravellerDetails shows nothing of itself.
type TravellerDetails struct {
	GivenNames     string          `json:"given_names"`
	Surname        string          `json:"surname"`
	DateOfBirth    string          `json:"date_of_birth,omitempty"`
	Nationality    string          `json:"nationality,omitempty"`
	PassportNumber string          `json:"passport_number,omitempty"`
	PassportExpiry string          `json:"passport_expiry,omitempty"`
	Loyalty        []LoyaltyNumber `json:"loyalty,omitempty"`
}

// LoyaltyNumber is a traveller's number in one programme.
type LoyaltyNumber struct {
	Programme string `json:"programme"`
	Number    string `json:"number"`
}

// travellerRedacted is all a traveller's details print as.
const travellerRedacted = "[traveller details]"

// Format prints travellerRedacted for every verb, so no fmt call, %v, %+v or %#v, prints a detail.
func (TravellerDetails) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, travellerRedacted) }

// LogValue logs travellerRedacted.
func (TravellerDetails) LogValue() slog.Value { return slog.StringValue(travellerRedacted) }

// Values is every detail as text, so that an answer from a service can be cleaned of any of them.
func (t TravellerDetails) Values() []string {
	out := []string{t.GivenNames, t.Surname, t.DateOfBirth, t.PassportNumber, t.PassportExpiry}
	for _, l := range t.Loyalty {
		out = append(out, l.Number)
	}
	return out
}

// ServiceBooking is a booking the service confirmed: its own reference for it, and the tickets it issued (B69.8).
type ServiceBooking struct {
	Code    string          `json:"code"`
	Tickets []ServiceTicket `json:"tickets,omitempty"`
}

// ServiceTicket is one ticket a service issued for a booking: the file, and which of the request's travellers it is in
// the name of (their index in ServiceBookingRequest.Travellers). Printed with fmt or logged with slog, it shows nothing
// of the file.
type ServiceTicket struct {
	Traveller   int    `json:"traveller"`
	FileName    string `json:"file_name"`
	ContentType string `json:"content_type"`
	Data        []byte `json:"data"`
}

// ServiceTicketMax is the largest ticket file Lens keeps, and ServiceTicketsMax the most tickets one booking keeps.
const (
	ServiceTicketMax  = 2 << 20
	ServiceTicketsMax = 20
)

// ticketMagic is each kind of ticket file Lens keeps, by the bytes it starts with: a PDF, a picture of a code, or an
// Apple Wallet pass (a zip).
var ticketMagic = map[string]string{"application/pdf": "%PDF-", "image/png": "\x89PNG\r\n\x1a\n", "application/vnd.apple.pkpass": "PK\x03\x04"}

// Format prints the ticket's name and type, never its file.
func (t ServiceTicket) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "[ticket %s %s, %d bytes]", t.FileName, t.ContentType, len(t.Data))
}

// LogValue logs the ticket's type and size, never its file.
func (t ServiceTicket) LogValue() slog.Value {
	return slog.GroupValue(slog.String("content_type", t.ContentType), slog.Int("bytes", len(t.Data)))
}

// cleanTickets keeps of ts the tickets in the name of one of the request's travellers (n of them) whose file is what
// its type says, under ServiceTicketMax, at most ServiceTicketsMax; the rest are dropped, since the booking stands.
func cleanTickets(ts []ServiceTicket, n int) []ServiceTicket {
	var out []ServiceTicket
	for _, t := range ts {
		magic, ok := ticketMagic[t.ContentType]
		if !ok || t.Traveller < 0 || t.Traveller >= n || len(t.Data) == 0 || len(t.Data) > ServiceTicketMax ||
			!strings.HasPrefix(string(t.Data[:min(len(t.Data), len(magic))]), magic) || len(out) == ServiceTicketsMax {
			continue
		}
		t.FileName = CleanOutsideText(ticketNameBad.ReplaceAllString(t.FileName, ""), 80)
		if t.FileName == "" {
			t.FileName = "ticket"
		}
		out = append(out, t)
	}
	return out
}

var ticketNameBad = regexp.MustCompile(`[^A-Za-z0-9 _.\-]`)

// ServiceBooker books one item at a service.
type ServiceBooker interface {
	Book(ctx context.Context, r ServiceBookingRequest) (ServiceBooking, error)
}

// PackageProtected is a door whose service says it carries package protection, so a trip of travel and a stay may be
// booked through it.
type PackageProtected interface {
	PackageProtection() bool
}

// Book books r at serviceID through its door. ErrServiceNotYet when the door does not book; ErrServiceBookingRefused
// when the service said no; ErrServiceUnavailable when it did not answer, and then nobody knows yet whether it booked:
// asked again under the same key, the service answers the booking it made, if it made one.
func (d *ServiceDoors) Book(ctx context.Context, serviceID string, r ServiceBookingRequest) (ServiceBooking, error) {
	d.mu.RLock()
	door, ok := d.doors[serviceID]
	d.mu.RUnlock()
	b, books := door.(ServiceBooker)
	if !ok || !books {
		return ServiceBooking{}, ErrServiceNotYet
	}
	if r.Key == "" || r.Ref == "" {
		return ServiceBooking{}, fmt.Errorf("%w: a booking names its reference and carries a key", ErrInvalid)
	}
	out, err := b.Book(ctx, r)
	if err != nil {
		return ServiceBooking{}, err
	}
	out.Code = CleanOutsideText(serviceRefBad.ReplaceAllString(out.Code, ""), serviceRefMax)
	if out.Code == "" {
		return ServiceBooking{}, fmt.Errorf("%w: it confirmed no booking code", ErrServiceUnavailable)
	}
	out.Tickets = cleanTickets(out.Tickets, len(r.Travellers))
	return out, nil
}

// Protected says whether serviceID's door says its service carries package protection.
func (d *ServiceDoors) Protected(serviceID string) bool {
	d.mu.RLock()
	door := d.doors[serviceID]
	d.mu.RUnlock()
	p, ok := door.(PackageProtected)
	return ok && p.PackageProtection()
}

// Book books one of the Sandbox test service's samples, with no network: any reference it answers, at any price, and
// the same key is the same booking code. An event issues one ticket, a PDF, in each traveller's name (B69.8). It
// carries no package protection.
func (p *TestServiceProvider) Book(_ context.Context, r ServiceBookingRequest) (ServiceBooking, error) {
	if !strings.HasPrefix(r.Ref, "test_") {
		return ServiceBooking{}, fmt.Errorf("%w: the Sandbox test service has no %q", ErrServiceBookingRefused, r.Ref)
	}
	sum := sha256.Sum256([]byte(r.Key))
	out := ServiceBooking{Code: "SBX-" + strings.ToUpper(hex.EncodeToString(sum[:5]))}
	if strings.HasPrefix(r.Ref, "test_event-") {
		for i, t := range r.Travellers {
			out.Tickets = append(out.Tickets, ServiceTicket{Traveller: i, FileName: fmt.Sprintf("ticket-%d.pdf", i+1), ContentType: "application/pdf",
				Data: []byte(fmt.Sprintf("%%PDF-1.4\n%% Sandbox test ticket %s, seat %d, admits %s %s\n%%%%EOF\n", out.Code, i+1, t.GivenNames, t.Surname))})
		}
	}
	return out, nil
}

// B69.12 — A SERVICE'S REFUND. A service returns money for a booking it made: its own id for the refund, and how much.
// Lens takes a refund once per id, so a callback the service sends again returns nothing more.

// ServiceRefund is money a service returned for the booking Lens made under Key: the service's own id for the refund,
// and the amount.
type ServiceRefund struct {
	Key      string `json:"key"`
	RefundID string `json:"refund_id"`
	Amount   Money  `json:"amount"`
}

// ServiceRefunder refunds part or all of a booking at a service.
type ServiceRefunder interface {
	Refund(ctx context.Context, key string, amount Money) (ServiceRefund, error)
}

// Refund asks serviceID's door to refund amount of the booking made under key. ErrServiceNotYet when the door does not
// refund.
func (d *ServiceDoors) Refund(ctx context.Context, serviceID, key string, amount Money) (ServiceRefund, error) {
	d.mu.RLock()
	door, ok := d.doors[serviceID]
	d.mu.RUnlock()
	rf, refunds := door.(ServiceRefunder)
	if !ok || !refunds {
		return ServiceRefund{}, ErrServiceNotYet
	}
	if key == "" || amount.Minor <= 0 || amount.Currency == "" {
		return ServiceRefund{}, fmt.Errorf("%w: a refund names its booking and an amount", ErrInvalid)
	}
	out, err := rf.Refund(ctx, key, amount)
	if err != nil {
		return ServiceRefund{}, err
	}
	out.RefundID = CleanOutsideText(serviceRefBad.ReplaceAllString(out.RefundID, ""), serviceRefMax)
	if out.RefundID == "" || out.Key != key || out.Amount != amount {
		return ServiceRefund{}, fmt.Errorf("%w: it confirmed no refund", ErrServiceUnavailable)
	}
	return out, nil
}

// Refund is the Sandbox test service's refund, with no network: the same booking and amount asked again is the same
// refund, as a callback sent twice is.
func (p *TestServiceProvider) Refund(_ context.Context, key string, amount Money) (ServiceRefund, error) {
	sum := sha256.Sum256([]byte(key + "\x00" + fmt.Sprint(amount.Minor) + "\x00" + amount.Currency))
	return ServiceRefund{Key: key, RefundID: "SBXR-" + strings.ToUpper(hex.EncodeToString(sum[:6])), Amount: amount}, nil
}
