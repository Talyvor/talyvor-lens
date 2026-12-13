package economy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/partners"
)

// travellers.go — B69.7: TRAVELLER DETAILS, LOCKED AND SENT ONLY TO THE SERVICE AT BOOKING.
//
// A workspace keeps the people it books for: the name as on the passport, the date of birth, the nationality, the
// passport's number and expiry, and loyalty numbers. All of it is sealed under LENS_PROVIDER_SECRET_KEK
// (internal/envelope), one data key a traveller, bound to the workspace and the traveller. Only the first name and the
// passport's last two characters are kept in the clear, for "Passport on file, ends 42".
//
// WHO SEES WHAT. The owner reads each traveller masked: the first name, the passport's ending, and every detail as
// "On file". An agent reads only the first name and "on file" (travellers_list), and names travellers by id when it
// books (service_book). The details are opened in one place, bookHeld, for the one call that books with the service,
// and go nowhere else: never into a tool result, a model prompt, a thread message, a log, a public page or an error.
// An error a service answers is cleaned of every detail before Lens keeps or shows it.
//
// WHO RECEIVED THEM. Before a service is sent a traveller's details, Lens records which service, which traveller (by
// first name), which plan and when, and sends nothing if it cannot record it. The owner reads that record; an agent
// cannot. Deleting a traveller deletes its details; the record of where they went stays.

var (
	ErrTraveller         = errors.New("economy: traveller")
	ErrTravellerNotFound = errors.New("economy: no such traveller")
	// ErrTravellerNoCustody: details are sealed under LENS_PROVIDER_SECRET_KEK, and it is not set.
	ErrTravellerNoCustody = errors.New("economy: traveller details cannot be kept here yet: LENS_PROVIDER_SECRET_KEK is not set")
)

// TravellerOnFile is how every kept detail reads, to the owner and to an agent.
const TravellerOnFile = "On file"

// travellerLoyaltyMax is how many loyalty numbers one traveller keeps.
const travellerLoyaltyMax = 10

var (
	travellerPassportRe = regexp.MustCompile(`^[A-Z0-9]{5,20}$`)
	travellerCountryRe  = regexp.MustCompile(`^[A-Z]{2,3}$`)
	travellerLoyaltyRe  = regexp.MustCompile(`^[A-Za-z0-9-]{1,30}$`)
)

// SetTravellerKeyring gives the store the keyring travellers' details are sealed under; without one, no traveller can
// be added and no booking carries one.
func (s *DualTokenStore) SetTravellerKeyring(ring *envelope.Keyring) { s.travellerRing = ring }

// TravellerInput is a traveller as the owner enters them. It prints and logs as nothing of itself.
type TravellerInput partners.TravellerDetails

// Format prints none of the details.
func (TravellerInput) Format(f fmt.State, verb rune) { partners.TravellerDetails{}.Format(f, verb) }

// LogValue logs none of the details.
func (TravellerInput) LogValue() slog.Value { return partners.TravellerDetails{}.LogValue() }

// Traveller is one traveller as the owner reads them: masked.
type Traveller struct {
	ID        string `json:"id"`
	FirstName string `json:"first_name"`
	// Passport is "Passport on file, ends 42", or "" when none is kept.
	Passport string `json:"passport,omitempty"`
	// Fields is each detail kept, as "On file".
	Fields    map[string]string `json:"fields"`
	CreatedAt time.Time         `json:"created_at"`
}

// AgentTraveller is one traveller as an agent reads them: the first name and "on file".
type AgentTraveller struct {
	ID        string `json:"id"`
	FirstName string `json:"first_name"`
	Details   string `json:"details"`
}

// TravellerSend is one send of a traveller's details to a service: who, which service, which plan, when.
type TravellerSend struct {
	TravellerID string    `json:"traveller_id"`
	Traveller   string    `json:"traveller"`
	ServiceID   string    `json:"service_id"`
	Service     string    `json:"service"`
	PlanID      string    `json:"plan_id"`
	Plan        string    `json:"plan"`
	SentAt      time.Time `json:"sent_at"`
}

func travellerAAD(workspaceID, id string) []byte {
	return []byte(workspaceID + "|traveller|" + id)
}

// cleanTravellerName is a name as on a passport: letters, spaces, hyphens, apostrophes and full stops, at most 100.
func cleanTravellerName(field, v string) (string, error) {
	v = strings.Join(strings.Fields(v), " ")
	if v == "" || utf8.RuneCountInString(v) > 100 {
		return "", fmt.Errorf("%w: %s is the name as on the passport, 1 to 100 characters", ErrTraveller, field)
	}
	for _, r := range v {
		if !unicode.IsLetter(r) && !unicode.Is(unicode.Mn, r) && !strings.ContainsRune(" -'.’", r) {
			return "", fmt.Errorf("%w: %s holds only letters, spaces, hyphens and apostrophes", ErrTraveller, field)
		}
	}
	return v, nil
}

func cleanTravellerDay(field, v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", nil
	}
	if _, err := time.Parse(time.DateOnly, v); err != nil {
		return "", fmt.Errorf("%w: %s is a date, YYYY-MM-DD", ErrTraveller, field)
	}
	return v, nil
}

// cleanTraveller checks in and answers it as kept, with the names of the details it holds. Its errors name a field,
// never what was in it.
func cleanTraveller(in TravellerInput, now time.Time) (partners.TravellerDetails, []string, error) {
	var d partners.TravellerDetails
	var err error
	if d.GivenNames, err = cleanTravellerName("given_names", in.GivenNames); err != nil {
		return d, nil, err
	}
	if d.Surname, err = cleanTravellerName("surname", in.Surname); err != nil {
		return d, nil, err
	}
	onFile := []string{"name"}
	if d.DateOfBirth, err = cleanTravellerDay("date_of_birth", in.DateOfBirth); err != nil {
		return d, nil, err
	}
	if d.DateOfBirth != "" {
		if d.DateOfBirth > now.Format(time.DateOnly) {
			return d, nil, fmt.Errorf("%w: date_of_birth is in the future", ErrTraveller)
		}
		onFile = append(onFile, "date_of_birth")
	}
	if d.Nationality = strings.ToUpper(strings.TrimSpace(in.Nationality)); d.Nationality != "" {
		if !travellerCountryRe.MatchString(d.Nationality) {
			return d, nil, fmt.Errorf("%w: nationality is the country's code, as on the passport (2 or 3 letters)", ErrTraveller)
		}
		onFile = append(onFile, "nationality")
	}
	d.PassportNumber = strings.ToUpper(strings.Join(strings.Fields(in.PassportNumber), ""))
	if d.PassportExpiry, err = cleanTravellerDay("passport_expiry", in.PassportExpiry); err != nil {
		return d, nil, err
	}
	if (d.PassportNumber == "") != (d.PassportExpiry == "") {
		return d, nil, fmt.Errorf("%w: a passport is kept with its number and its expiry together", ErrTraveller)
	}
	if d.PassportNumber != "" {
		if !travellerPassportRe.MatchString(d.PassportNumber) {
			return d, nil, fmt.Errorf("%w: passport_number is 5 to 20 letters and digits", ErrTraveller)
		}
		onFile = append(onFile, "passport_number", "passport_expiry")
	}
	if len(in.Loyalty) > travellerLoyaltyMax {
		return d, nil, fmt.Errorf("%w: at most %d loyalty numbers", ErrTraveller, travellerLoyaltyMax)
	}
	for _, l := range in.Loyalty {
		p := strings.Join(strings.Fields(partners.CleanOutsideText(l.Programme, 60)), " ")
		n := strings.TrimSpace(l.Number)
		if p == "" || !travellerLoyaltyRe.MatchString(n) {
			return d, nil, fmt.Errorf("%w: a loyalty number names its programme and is 1 to 30 letters, digits and hyphens", ErrTraveller)
		}
		d.Loyalty = append(d.Loyalty, partners.LoyaltyNumber{Programme: p, Number: n})
	}
	if len(d.Loyalty) > 0 {
		onFile = append(onFile, "loyalty")
	}
	return d, onFile, nil
}

// AddTraveller keeps in for workspaceID, sealed, and answers it masked.
func (s *DualTokenStore) AddTraveller(ctx context.Context, workspaceID string, in TravellerInput) (Traveller, error) {
	if s.travellerRing == nil {
		return Traveller{}, ErrTravellerNoCustody
	}
	d, onFile, err := cleanTraveller(in, time.Now().UTC())
	if err != nil {
		return Traveller{}, err
	}
	id := "trv_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	plain, err := json.Marshal(d)
	if err != nil {
		return Traveller{}, fmt.Errorf("economy: traveller: %w", err)
	}
	sealed, err := s.travellerRing.Seal(plain, travellerAAD(workspaceID, id))
	clear(plain)
	if err != nil {
		return Traveller{}, fmt.Errorf("economy: traveller: %w", err)
	}
	raw, err := json.Marshal(sealed)
	if err != nil {
		return Traveller{}, fmt.Errorf("economy: traveller: %w", err)
	}
	ends := ""
	if n := len(d.PassportNumber); n > 0 {
		ends = d.PassportNumber[n-2:]
	}
	row := s.pool.QueryRow(ctx, `INSERT INTO travellers (id, workspace_id, first_name, passport_ends, on_file, details_sealed)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id, first_name, passport_ends, on_file, created_at`,
		id, workspaceID, strings.Fields(d.GivenNames)[0], ends, onFile, string(raw))
	t, err := scanTraveller(row)
	if err != nil {
		return Traveller{}, errors.New("economy: the traveller could not be kept")
	}
	return t, nil
}

func scanTraveller(row pgx.Row) (Traveller, error) {
	var t Traveller
	var ends string
	var onFile []string
	if err := row.Scan(&t.ID, &t.FirstName, &ends, &onFile, &t.CreatedAt); err != nil {
		return t, err
	}
	if ends != "" {
		t.Passport = "Passport on file, ends " + ends
	}
	t.Fields = make(map[string]string, len(onFile))
	for _, f := range onFile {
		t.Fields[f] = TravellerOnFile
	}
	return t, nil
}

// Travellers is workspaceID's travellers, masked, the first kept first.
func (s *DualTokenStore) Travellers(ctx context.Context, workspaceID string) ([]Traveller, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, first_name, passport_ends, on_file, created_at FROM travellers
		WHERE workspace_id = $1 ORDER BY created_at, id`, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("economy: travellers: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Traveller, error) { return scanTraveller(row) })
	if err != nil {
		return nil, fmt.Errorf("economy: travellers: %w", err)
	}
	return out, nil
}

// DeleteTraveller deletes traveller id of workspaceID, and with it the only copy of its details.
func (s *DualTokenStore) DeleteTraveller(ctx context.Context, workspaceID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM travellers WHERE workspace_id = $1 AND id = $2`, workspaceID, id)
	if err != nil {
		return fmt.Errorf("economy: travellers: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrTravellerNotFound
	}
	return nil
}

// AgentTravellers is workspaceID's travellers as its agent agentID reads them: each one's id, first name and "on file".
func (s *DualTokenStore) AgentTravellers(ctx context.Context, workspaceID, agentID string) ([]AgentTraveller, error) {
	if err := threadAgent(ctx, s.pool, workspaceID, agentID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT id, first_name FROM travellers WHERE workspace_id = $1 ORDER BY created_at, id`, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("economy: travellers: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (AgentTraveller, error) {
		t := AgentTraveller{Details: "on file"}
		return t, row.Scan(&t.ID, &t.FirstName)
	})
	if err != nil {
		return nil, fmt.Errorf("economy: travellers: %w", err)
	}
	return out, nil
}

// TravellerSends is every send of workspaceID's travellers' details to a service, the latest first.
func (s *DualTokenStore) TravellerSends(ctx context.Context, workspaceID string) ([]TravellerSend, error) {
	rows, err := s.pool.Query(ctx, `SELECT traveller_id, traveller_name, provider_id, service_name, plan_id, plan_title, sent_at
		FROM traveller_sends WHERE workspace_id = $1 ORDER BY sent_at DESC, id DESC`, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("economy: travellers: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (TravellerSend, error) {
		var t TravellerSend
		return t, row.Scan(&t.TravellerID, &t.Traveller, &t.ServiceID, &t.Service, &t.PlanID, &t.Plan, &t.SentAt)
	})
	if err != nil {
		return nil, fmt.Errorf("economy: travellers: %w", err)
	}
	return out, nil
}

// travellersOf checks that every id names a traveller of workspaceID, and answers them once each, in order.
func (s *DualTokenStore) travellersOf(ctx context.Context, workspaceID string, ids []string) ([]string, error) {
	var out []string
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return []string{}, nil
	}
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM travellers WHERE workspace_id = $1 AND id = ANY($2)`, workspaceID, out).Scan(&n); err != nil {
		return nil, fmt.Errorf("economy: travellers: %w", err)
	}
	if n != len(out) {
		return nil, fmt.Errorf("%w: travellers_list names the travellers your owner keeps", ErrTravellerNotFound)
	}
	return out, nil
}

// openTravellers opens the details of travellers ids of workspaceID, for the one call that books with a service, with
// each one's first name. ErrTravellerNotFound when one is no longer kept.
func (s *DualTokenStore) openTravellers(ctx context.Context, workspaceID string, ids []string) ([]partners.TravellerDetails, []string, error) {
	if s.travellerRing == nil {
		return nil, nil, ErrTravellerNoCustody
	}
	details, names := make([]partners.TravellerDetails, 0, len(ids)), make([]string, 0, len(ids))
	for _, id := range ids {
		var name string
		var raw []byte
		err := s.pool.QueryRow(ctx, `SELECT first_name, details_sealed FROM travellers WHERE workspace_id = $1 AND id = $2`, workspaceID, id).Scan(&name, &raw)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, ErrTravellerNotFound
		}
		if err != nil {
			return nil, nil, fmt.Errorf("economy: travellers: %w", err)
		}
		var sealed envelope.Sealed
		if err := json.Unmarshal(raw, &sealed); err != nil {
			return nil, nil, fmt.Errorf("economy: traveller %s cannot be opened", id)
		}
		var d partners.TravellerDetails
		if err := s.travellerRing.Use(sealed, travellerAAD(workspaceID, id), func(pt []byte) error { return json.Unmarshal(pt, &d) }); err != nil {
			return nil, nil, fmt.Errorf("economy: traveller %s cannot be opened, so it must be entered again", id)
		}
		details, names = append(details, d), append(names, name)
	}
	return details, names, nil
}

// scrubTravellers is text with every one of details' values taken out, so that a service answering them back puts
// none of them into what Lens keeps or shows.
func scrubTravellers(text string, details []partners.TravellerDetails) string {
	for _, d := range details {
		for _, v := range d.Values() {
			if len(v) < 2 {
				continue
			}
			text = regexp.MustCompile(`(?i)`+regexp.QuoteMeta(v)).ReplaceAllString(text, "[on file]")
		}
	}
	return text
}
