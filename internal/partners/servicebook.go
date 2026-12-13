package partners

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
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

// ServiceBooking is a booking the service confirmed: its own reference for it.
type ServiceBooking struct {
	Code string `json:"code"`
}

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
// the same key is the same booking code. It carries no package protection.
func (p *TestServiceProvider) Book(_ context.Context, r ServiceBookingRequest) (ServiceBooking, error) {
	if !strings.HasPrefix(r.Ref, "test_") {
		return ServiceBooking{}, fmt.Errorf("%w: the Sandbox test service has no %q", ErrServiceBookingRefused, r.Ref)
	}
	sum := sha256.Sum256([]byte(r.Key))
	return ServiceBooking{Code: "SBX-" + strings.ToUpper(hex.EncodeToString(sum[:5]))}, nil
}
