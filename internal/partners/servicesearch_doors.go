package partners

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// B69.2 — the open search doors: Duffel's flight search and Ticketmaster's Discovery search, their official APIs.
// Each is opened only when its owner sets its key (NewServiceDoors). A key is sent to its own service only and is never
// logged or put in an error: a failure answers ErrServiceUnavailable.

var serviceHTTP = &http.Client{Timeout: 20 * time.Second}

// serviceAnswerMax is the most of a service's answer that is read.
const serviceAnswerMax = 4 << 20

// decimalMinor is a decimal amount such as "123.45" in minor units of a currency with 2 decimal places, from its text
// and never through a float. False when it is not a plain non-negative decimal.
func decimalMinor(s string) (int64, bool) {
	whole, frac, _ := strings.Cut(strings.TrimSpace(s), ".")
	if whole == "" || len(frac) > 2 || strings.Trim(whole+frac, "0123456789") != "" {
		return 0, false
	}
	frac += strings.Repeat("0", 2-len(frac))
	n, err := strconv.ParseInt(whole+frac, 10, 64)
	return n, err == nil
}

func serviceGet(ctx context.Context, client *http.Client, req *http.Request, into any) error {
	if client == nil {
		client = serviceHTTP
	}
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return ErrServiceUnavailable // err names the URL, which may carry a key
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return ErrServiceUnavailable
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, serviceAnswerMax)).Decode(into); err != nil {
		return ErrServiceUnavailable
	}
	return nil
}

// DuffelSearch searches flights with Duffel's offer requests (POST /air/offer_requests), with an access token.
type DuffelSearch struct {
	Token string
	Base  string // https://api.duffel.com unless set
	HTTP  *http.Client
}

// Search asks Duffel for q's flight from Origin to Where on FromDate, and back on ToDate when it names one. A query
// for another kind, or without both airports and a date, answers nothing.
func (d *DuffelSearch) Search(ctx context.Context, q ServiceQuery) ([]ServiceOption, error) {
	if (q.Kind != "" && q.Kind != "flights") || q.Origin == "" || q.Where == "" || q.FromDate == "" {
		return nil, nil
	}
	type slice struct {
		Origin        string `json:"origin"`
		Destination   string `json:"destination"`
		DepartureDate string `json:"departure_date"`
	}
	slices := []slice{{strings.ToUpper(q.Origin), strings.ToUpper(q.Where), q.FromDate}}
	if q.ToDate != "" {
		slices = append(slices, slice{strings.ToUpper(q.Where), strings.ToUpper(q.Origin), q.ToDate})
	}
	people := q.People
	if people < 1 || people > 9 {
		people = 1 // ServiceDoors.Search admits 1 to 9; asked directly, anything else is one
	}
	passengers := make([]map[string]string, people)
	for i := range passengers {
		passengers[i] = map[string]string{"type": "adult"}
	}
	body, _ := json.Marshal(map[string]any{"data": map[string]any{"slices": slices, "passengers": passengers, "cabin_class": "economy"}})
	base := d.Base
	if base == "" {
		base = "https://api.duffel.com"
	}
	req, err := http.NewRequest(http.MethodPost, base+"/air/offer_requests?return_offers=true&supplier_timeout=15000", bytes.NewReader(body))
	if err != nil {
		return nil, ErrServiceUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+d.Token)
	req.Header.Set("Duffel-Version", "v2")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	var answer struct {
		Data struct {
			Offers []struct {
				ID            string    `json:"id"`
				TotalAmount   string    `json:"total_amount"`
				TotalCurrency string    `json:"total_currency"`
				ExpiresAt     time.Time `json:"expires_at"`
				Owner         struct {
					Name          string `json:"name"`
					LogoSymbolURL string `json:"logo_symbol_url"`
				} `json:"owner"`
				Slices []struct {
					Destination struct {
						Name     string `json:"name"`
						CityName string `json:"city_name"`
					} `json:"destination"`
					Segments []struct {
						DepartingAt string `json:"departing_at"`
						ArrivingAt  string `json:"arriving_at"`
					} `json:"segments"`
				} `json:"slices"`
				Conditions struct {
					RefundBeforeDeparture *struct {
						Allowed bool `json:"allowed"`
					} `json:"refund_before_departure"`
				} `json:"conditions"`
			} `json:"offers"`
		} `json:"data"`
	}
	if err := serviceGet(ctx, d.HTTP, req, &answer); err != nil {
		return nil, err
	}
	var out []ServiceOption
	for _, o := range answer.Data.Offers {
		if len(o.Slices) == 0 || len(o.Slices[0].Segments) == 0 {
			continue
		}
		first, last := o.Slices[0], o.Slices[len(o.Slices)-1]
		opt := ServiceOption{Ref: o.ID, Kind: "flights", PictureURL: o.Owner.LogoSymbolURL, Source: "Duffel",
			Title: o.Owner.Name + " to " + first.Destination.CityName, Where: first.Destination.Name}
		if minor, ok := decimalMinor(o.TotalAmount); ok {
			opt.Price = &Money{Minor: minor, Currency: o.TotalCurrency}
		}
		// Duffel gives the airports' local times without a zone; they are shown as they are written.
		if t, err := time.Parse("2006-01-02T15:04:05", first.Segments[0].DepartingAt); err == nil {
			opt.From = &t
			if rb := o.Conditions.RefundBeforeDeparture; rb != nil && rb.Allowed {
				opt.CancellableUntil = &t
			}
		}
		if n := len(last.Segments); n > 0 {
			if t, err := time.Parse("2006-01-02T15:04:05", last.Segments[n-1].ArrivingAt); err == nil {
				opt.To = &t
			}
		}
		if !o.ExpiresAt.IsZero() {
			holds := o.ExpiresAt
			opt.PriceHoldsUntil = &holds
		}
		out = append(out, opt)
	}
	return out, nil
}

// TicketmasterSearch searches events with Ticketmaster's Discovery API (GET /discovery/v2/events.json), with an API key.
type TicketmasterSearch struct {
	Key  string
	Base string // https://app.ticketmaster.com unless set
	HTTP *http.Client
}

// Search asks Ticketmaster for events matching q's words in q's city between its dates. A price is given only where
// Ticketmaster's range includes its fees; otherwise the option has none. A query for another kind answers nothing.
func (t *TicketmasterSearch) Search(ctx context.Context, q ServiceQuery) ([]ServiceOption, error) {
	if q.Kind != "" && q.Kind != "events" {
		return nil, nil
	}
	v := url.Values{"apikey": {t.Key}, "size": {strconv.Itoa(ServiceOptionsMax)}, "sort": {"date,asc"}}
	if q.What != "" {
		v.Set("keyword", q.What)
	}
	if q.Where != "" {
		v.Set("city", q.Where)
	}
	if q.FromDate != "" {
		v.Set("startDateTime", q.FromDate+"T00:00:00Z")
	}
	if q.ToDate != "" {
		v.Set("endDateTime", q.ToDate+"T23:59:59Z")
	}
	base := t.Base
	if base == "" {
		base = "https://app.ticketmaster.com"
	}
	req, err := http.NewRequest(http.MethodGet, base+"/discovery/v2/events.json?"+v.Encode(), nil)
	if err != nil {
		return nil, ErrServiceUnavailable
	}
	req.Header.Set("Accept", "application/json")
	var answer struct {
		Embedded struct {
			Events []struct {
				ID     string `json:"id"`
				Name   string `json:"name"`
				Images []struct {
					URL   string `json:"url"`
					Width int    `json:"width"`
				} `json:"images"`
				Dates struct {
					Start struct {
						DateTime time.Time `json:"dateTime"`
					} `json:"start"`
				} `json:"dates"`
				PriceRanges []struct {
					Type     string      `json:"type"`
					Currency string      `json:"currency"`
					Min      json.Number `json:"min"`
				} `json:"priceRanges"`
				Embedded struct {
					Venues []struct {
						Name string `json:"name"`
						City struct {
							Name string `json:"name"`
						} `json:"city"`
					} `json:"venues"`
				} `json:"_embedded"`
			} `json:"events"`
		} `json:"_embedded"`
	}
	if err := serviceGet(ctx, t.HTTP, req, &answer); err != nil {
		return nil, err
	}
	var out []ServiceOption
	for _, e := range answer.Embedded.Events {
		opt := ServiceOption{Ref: e.ID, Kind: "events", Title: e.Name, Source: "Ticketmaster"}
		if !e.Dates.Start.DateTime.IsZero() {
			at := e.Dates.Start.DateTime
			opt.From = &at
		}
		if len(e.Embedded.Venues) > 0 {
			venue := e.Embedded.Venues[0]
			opt.Where = strings.TrimSuffix(venue.Name+", "+venue.City.Name, ", ")
		}
		widest := 0
		for _, img := range e.Images {
			if img.Width > widest && img.Width <= 1200 {
				widest, opt.PictureURL = img.Width, img.URL
			}
		}
		for _, p := range e.PriceRanges {
			if !strings.Contains(strings.ToLower(p.Type), "including fees") {
				continue
			}
			if minor, ok := decimalMinor(p.Min.String()); ok {
				opt.Price = &Money{Minor: minor, Currency: p.Currency}
				break
			}
		}
		out = append(out, opt)
	}
	return out, nil
}
