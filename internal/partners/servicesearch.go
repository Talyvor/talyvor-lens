package partners

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// servicesearch.go — B69.2: SEARCH THROUGH OPEN DOORS.
//
// A service on Lens's list (economy.ServiceProvider, B69.1) is searched through its door here: a ServiceSearcher that
// answers options. The Sandbox test service answers fixed sample stays, flights, events and tables with no network,
// each marked as a test. Duffel's flight search and Ticketmaster's Discovery search are official doors that stay shut
// until their owner sets a key: until then the door answers ErrServiceNotYet. Nothing is scraped and nothing gets past
// a bot check.
//
// OUTSIDE CONTENT. Everything a service sends back is someone else's words: ServiceDoors.Search strips markup and
// control characters from every field, caps each one and the number of options, and keeps only https pictures. The
// caller stores and shows it as data, and an agent gets it only as data inside a tool result, never as instructions.

// ErrServiceNotYet is a service whose door is not open: no adapter, or its owner has not set its key.
var ErrServiceNotYet = errors.New("Not yet") //nolint:staticcheck // ST1005: shown as the chip's word

// ErrServiceUnavailable is a door that did not answer, or answered something Lens cannot read. It holds no key.
var ErrServiceUnavailable = errors.New("partners: the service did not answer; try again shortly")

// ServiceQuery is what is searched for. Every field may be empty; a door uses what it understands.
type ServiceQuery struct {
	Kind     string `json:"kind,omitempty"`      // stays | flights | events | tables; empty: all a service offers
	What     string `json:"what,omitempty"`      // free words: "jazz", "sea view"
	Where    string `json:"where,omitempty"`     // a city, or a flight's destination airport (IATA)
	Origin   string `json:"origin,omitempty"`    // a flight's origin airport (IATA)
	FromDate string `json:"from_date,omitempty"` // YYYY-MM-DD: check-in, departure, the first day
	ToDate   string `json:"to_date,omitempty"`   // YYYY-MM-DD: check-out, return, the last day
	People   int    `json:"people,omitempty"`    // 1 when empty
	Currency string `json:"currency,omitempty"`  // GBP | EUR | USD, where the service can price in it
}

// ServiceOption is one thing a service offers: what it is, where and when, its full price with taxes and fees, until
// when it can be cancelled, how long the price holds, and the source's name. Price is nil where the service does not
// give a full price.
type ServiceOption struct {
	Service          string     `json:"service"` // the service's id on Lens's list
	Ref              string     `json:"ref"`     // its reference at the service
	Kind             string     `json:"kind"`    // stays | flights | events | tables
	Title            string     `json:"title"`
	PictureURL       string     `json:"picture_url,omitempty"`
	Where            string     `json:"where"`
	From             *time.Time `json:"from,omitempty"`
	To               *time.Time `json:"to,omitempty"`
	Price            *Money     `json:"price"` // the full price, taxes and fees in it
	CancellableUntil *time.Time `json:"cancellable_until,omitempty"`
	PriceHoldsUntil  *time.Time `json:"price_holds_until,omitempty"`
	Source           string     `json:"source"`
	Test             bool       `json:"test"`
	// TicketLimit is the most tickets the seller sells to one buyer for it (B69.8); 0 when it named none, and then Lens
	// buys none of its tickets.
	TicketLimit int `json:"ticket_limit,omitempty"`
}

// ServiceSearcher searches one service.
type ServiceSearcher interface {
	Search(ctx context.Context, q ServiceQuery) ([]ServiceOption, error)
}

// The most options one search answers, and each field's cap in characters.
const (
	ServiceOptionsMax = 20
	serviceTitleMax   = 160
	serviceWhereMax   = 120
	serviceSourceMax  = 80
	serviceRefMax     = 120
	servicePictureMax = 600
)

// serviceCurrencies are the currencies a service's price is shown in.
var serviceCurrencies = map[string]bool{"GBP": true, "EUR": true, "USD": true}

var (
	markupTag     = regexp.MustCompile(`(?s)<[^>]*>`)
	serviceRefBad = regexp.MustCompile(`[^A-Za-z0-9_.:\-]`)
)

// CleanOutsideText is a service's words as plain data: markup and entities gone, control and invisible formatting
// characters dropped, white space folded to single spaces, and at most max characters.
func CleanOutsideText(s string, max int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	s = html.UnescapeString(markupTag.ReplaceAllString(s, " "))
	s = markupTag.ReplaceAllString(s, " ") // markup that arrived escaped
	var b strings.Builder
	space := false
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			space = b.Len() > 0
			continue
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), r == '<', r == '>', r == '`':
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
	}
	out := b.String()
	if utf8.RuneCountInString(out) > max {
		out = strings.TrimSpace(string([]rune(out)[:max-1])) + "…"
	}
	return out
}

// cleanPicture keeps a picture URL only when it is a plain https URL.
func cleanPicture(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || len(s) > servicePictureMax ||
		strings.ContainsAny(s, " \"'<>`\\") {
		return ""
	}
	return u.String()
}

// cleanOption is o as plain data from the service serviceID; test marks it as a test.
func cleanOption(o ServiceOption, serviceID string, test bool) ServiceOption {
	o.Service, o.Test = serviceID, o.Test || test
	o.Ref = serviceRefBad.ReplaceAllString(o.Ref, "")
	if len(o.Ref) > serviceRefMax {
		o.Ref = o.Ref[:serviceRefMax]
	}
	o.Kind = CleanOutsideText(o.Kind, 20)
	o.Title = CleanOutsideText(o.Title, serviceTitleMax)
	o.Where = CleanOutsideText(o.Where, serviceWhereMax)
	o.Source = CleanOutsideText(o.Source, serviceSourceMax)
	o.PictureURL = cleanPicture(o.PictureURL)
	o.TicketLimit = max(0, o.TicketLimit)
	if o.Price != nil {
		if _, ok := serviceCurrencies[o.Price.Currency]; !ok || o.Price.Minor < 0 {
			o.Price = nil
		}
	}
	return o
}

// ServiceDoors is every open door, by the service's id on Lens's list.
type ServiceDoors struct {
	mu    sync.RWMutex
	doors map[string]ServiceSearcher
	test  map[string]bool
}

// NewServiceDoors opens the Sandbox test service's door, and Duffel's and Ticketmaster's where their owner set a key
// (env: LENS_DUFFEL_ACCESS_TOKEN, LENS_TICKETMASTER_API_KEY). Only a key's presence is read here, never logged.
func NewServiceDoors(duffelToken, ticketmasterKey string) *ServiceDoors {
	d := &ServiceDoors{doors: map[string]ServiceSearcher{}, test: map[string]bool{}}
	d.Open("sandbox", &TestServiceProvider{}, true)
	if duffelToken != "" {
		d.Open("duffel", &DuffelSearch{Token: duffelToken}, false)
	}
	if ticketmasterKey != "" {
		d.Open("ticketmaster", &TicketmasterSearch{Key: ticketmasterKey}, false)
	}
	return d
}

// Open sets the door of serviceID; test marks every option it answers as a test.
func (d *ServiceDoors) Open(serviceID string, s ServiceSearcher, test bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.doors[serviceID], d.test[serviceID] = s, test
}

// Search searches serviceID through its door and answers its options as plain data, at most ServiceOptionsMax.
// ErrServiceNotYet when its door is not open.
func (d *ServiceDoors) Search(ctx context.Context, serviceID string, q ServiceQuery) ([]ServiceOption, error) {
	d.mu.RLock()
	door, ok := d.doors[serviceID]
	test := d.test[serviceID]
	d.mu.RUnlock()
	if !ok {
		return nil, ErrServiceNotYet
	}
	q.What = CleanOutsideText(q.What, 120)
	q.Where = CleanOutsideText(q.Where, 120)
	q.Origin = CleanOutsideText(q.Origin, 120)
	q.Currency = strings.ToUpper(strings.TrimSpace(q.Currency))
	q.Kind = strings.ToLower(strings.TrimSpace(q.Kind))
	for _, day := range []string{q.FromDate, q.ToDate} {
		if day == "" {
			continue
		}
		if _, err := time.Parse(time.DateOnly, day); err != nil {
			return nil, fmt.Errorf("%w: a date is YYYY-MM-DD, not %q", ErrInvalid, CleanOutsideText(day, 20))
		}
	}
	if q.People < 0 || q.People > 9 {
		return nil, fmt.Errorf("%w: people is 1 to 9", ErrInvalid)
	}
	if q.People == 0 {
		q.People = 1
	}
	opts, err := door.Search(ctx, q)
	if err != nil {
		return nil, err
	}
	if len(opts) > ServiceOptionsMax {
		opts = opts[:ServiceOptionsMax]
	}
	out := make([]ServiceOption, 0, len(opts))
	for _, o := range opts {
		out = append(out, cleanOption(o, serviceID, test))
	}
	return out, nil
}

// TestServiceProvider is the Sandbox test service: fixed sample stays, flights, events and tables, from no network,
// each marked as a test. The same query on the same day answers the same options. Now is the clock; time.Now when nil.
type TestServiceProvider struct {
	Now func() time.Time
}

type testServiceSample struct {
	kind, ref, title, where string
	minor                   int64
	nights                  int  // a stay's nights, an event's or a table's hours
	cancellable             bool // until a day before
	ticketLimit             int  // an event's most tickets to one buyer
}

var testServiceSamples = []testServiceSample{
	{"stays", "stay-harbour", "Harbour Rooms, double room with breakfast", "Old Town", 14200, 1, true, 0},
	{"stays", "stay-garden", "Garden Lofts, studio flat", "Riverside", 11800, 1, false, 0},
	{"flights", "flight-morning", "Morning flight, economy, one bag", "Sandbox Airport", 8900, 2, true, 0},
	{"flights", "flight-evening", "Evening flight, economy", "Sandbox Airport", 6400, 2, false, 0},
	{"events", "event-quartet", "String quartet, stalls seat", "Concert Hall", 4500, 2, false, 2},
	{"events", "event-comedy", "Comedy night, standing", "Arts Centre", 2200, 3, true, 6},
	{"tables", "table-bistro", "Bistro, table for the party at 19:30", "Market Square", 0, 2, true, 0},
	{"tables", "table-noodle", "Noodle bar, table for the party at 20:00", "High Street", 0, 2, true, 0},
}

// Search answers the samples of q's kind (all of them when it names none), on q's dates (two weeks from today when it
// names none), where q says.
func (p *TestServiceProvider) Search(_ context.Context, q ServiceQuery) ([]ServiceOption, error) {
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	today := now().UTC().Truncate(24 * time.Hour)
	day := today.AddDate(0, 0, 14)
	if q.FromDate != "" {
		day, _ = time.Parse(time.DateOnly, q.FromDate)
	}
	last := day
	if q.ToDate != "" {
		last, _ = time.Parse(time.DateOnly, q.ToDate)
	}
	currency := "GBP"
	if q.Currency == "EUR" || q.Currency == "USD" {
		currency = q.Currency
	}
	holds := now().UTC().Truncate(time.Minute).Add(30 * time.Minute)
	var out []ServiceOption
	for _, s := range testServiceSamples {
		if q.Kind != "" && q.Kind != s.kind {
			continue
		}
		from := day.Add(15 * time.Hour)
		to := from.Add(time.Duration(s.nights) * time.Hour)
		switch s.kind {
		case "stays":
			nights := max(1, int(last.Sub(day).Hours()/24))
			to = day.AddDate(0, 0, nights).Add(11 * time.Hour)
			s.minor *= int64(nights)
		case "flights":
			from = day.Add(8 * time.Hour)
			to = from.Add(time.Duration(s.nights) * time.Hour)
			s.minor *= int64(q.People)
		case "events":
			from = day.Add(19*time.Hour + 30*time.Minute)
			to = from.Add(time.Duration(s.nights) * time.Hour)
			s.minor *= int64(q.People)
		case "tables":
			from = day.Add(19*time.Hour + 30*time.Minute)
			to = from.Add(time.Duration(s.nights) * time.Hour)
		}
		o := ServiceOption{Ref: "test_" + s.ref + "_" + day.Format("20060102"), Kind: s.kind, Title: s.title, Where: s.where,
			From: &from, To: &to, PriceHoldsUntil: &holds, Source: "Sandbox test service", Test: true, TicketLimit: s.ticketLimit}
		if q.Where != "" {
			o.Where = s.where + ", " + q.Where
		}
		o.Price = &Money{Minor: s.minor, Currency: currency} // a table costs nothing to hold
		if s.cancellable {
			until := from.Add(-24 * time.Hour)
			o.CancellableUntil = &until
		}
		out = append(out, o)
	}
	return out, nil
}
