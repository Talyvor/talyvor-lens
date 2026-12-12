package economy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/passkey"
)

// agent_services.go — B69.1: SERVICES AN AGENT CAN HOLD.
//
// THE LIST. service_providers is Lens's list of services, the same for every workspace: each with its kind, its door
// (through Talyvor, the owner's own account there, or a business on Talyvor), the abilities it offers out of search,
// book, change and cancel, test or live, and live or not_yet. A service with no door for agents yet is not_yet: it is
// shown, it can be asked to "Tell me when" (one row per workspace and service), and nothing connects to it.
//
// A CONNECTION. The owner gives an agent a service with the abilities it may use there, within those the service
// offers, and its own limit, the most for one booking, in a currency. Search is always one of them. Connecting, or
// widening a connection (a new ability, a higher limit, another currency), loosens control as a rules raise does: once
// the workspace has a passkey or device key it takes an assertion by one of them over a single-use challenge naming the
// agent, the service, the abilities and the limit (ServiceGrantChallenge), and it is refused while the workspace is
// locked down. Narrowing and disconnecting take effect at once, unsigned. A change revokes the row in force and writes
// a new one, so the history stays.
//
// THE CHECK. Every service call (B69.2 on) goes through AuthorizeServiceCall, on the server: a service the agent was
// not given, or an ability it was not given there, is ErrServiceNotGranted. Search and, since B69.6, book can be granted
// and used; change and cancel are ErrServiceNotYet.
//
// ASKING. The agent may show its owner a service to connect, as a card in its thread (SuggestServiceConnect, MCP
// service_suggest_connect). It names a service from the list and grants nothing; the card is drawn from the list and
// the connection in force when it is read, never from the agent's words.

// The abilities a service offers and an agent may be given, in the order they are shown.
const (
	ServiceSearch = "search"
	ServiceBook   = "book"
	ServiceChange = "change"
	ServiceCancel = "cancel"
)

var serviceAbilities = []string{ServiceSearch, ServiceBook, ServiceChange, ServiceCancel}

// serviceAbilitiesNow are the abilities that may be granted and used today: search, and book (B69.6).
var serviceAbilitiesNow = map[string]bool{ServiceSearch: true, ServiceBook: true}

// serviceCurrencies are the currencies a connection's limit may be in.
var serviceCurrencies = map[string]bool{"GBP": true, "EUR": true, "USD": true}

var (
	ErrServiceNotFound   = errors.New("economy: no such service")
	ErrServiceNotYet     = errors.New("Not yet") //nolint:staticcheck // ST1005: shown as the chip's word
	ErrServiceNotGranted = errors.New("economy: this agent was not given that service, or not that ability there")
	ErrServiceGrant      = errors.New("economy: service connection")
)

// ServiceProvider is one service on Lens's list. TellMeWhen is whether the reading workspace asked to be told when it
// opens.
type ServiceProvider struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Kind       string   `json:"kind"`      // stays | flights | events | tables | other
	Door       string   `json:"door"`      // talyvor | own_account | business
	Abilities  []string `json:"abilities"` // what it offers, of search, book, change and cancel
	Mode       string   `json:"mode"`      // test | live
	Status     string   `json:"status"`    // live | not_yet
	TellMeWhen bool     `json:"tell_me_when"`
}

// ServiceGrant is what the owner gives an agent at a service: the abilities, and the most for one booking.
type ServiceGrant struct {
	Abilities  []string `json:"abilities"`
	LimitMinor int64    `json:"limit_minor"`
	Currency   string   `json:"currency"`
}

// AgentService is a connection in force: the service and what the agent was given there.
type AgentService struct {
	Service     ServiceProvider `json:"service"`
	Abilities   []string        `json:"abilities"`
	LimitMinor  int64           `json:"limit_minor"`
	Currency    string          `json:"currency"`
	ConnectedAt time.Time       `json:"connected_at"`
}

// ServiceSuggestion is a service the agent showed its owner to connect, as its thread draws it.
type ServiceSuggestion struct {
	ID         string          `json:"id"`
	Service    ServiceProvider `json:"service"`
	Connection *AgentService   `json:"connection"` // in force when it is read; null: not connected
	CreatedAt  time.Time       `json:"created_at"`
}

const serviceProviderColumns = `p.id, p.name, p.kind, p.door, p.abilities, p.mode, p.status`

func scanServiceProvider(row pgx.Row, extra ...any) (ServiceProvider, error) {
	var p ServiceProvider
	err := row.Scan(append([]any{&p.ID, &p.Name, &p.Kind, &p.Door, &p.Abilities, &p.Mode, &p.Status}, extra...)...)
	return p, err
}

// ServiceCatalogue is Lens's list of services, open ones first, with whether workspaceID asked to be told when each opens.
func (s *DualTokenStore) ServiceCatalogue(ctx context.Context, workspaceID string) ([]ServiceProvider, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+serviceProviderColumns+`,
		EXISTS (SELECT 1 FROM service_tell_me_when t WHERE t.workspace_id = $1 AND t.provider_id = p.id)
		FROM service_providers p ORDER BY p.status = 'not_yet', p.name, p.id`, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("economy: services: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ServiceProvider, error) {
		var tell bool
		p, err := scanServiceProvider(row, &tell)
		p.TellMeWhen = tell
		return p, err
	})
}

func serviceProvider(ctx context.Context, q pgxDB, providerID string) (ServiceProvider, error) {
	p, err := scanServiceProvider(q.QueryRow(ctx, `SELECT `+serviceProviderColumns+` FROM service_providers p WHERE p.id = $1`, providerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrServiceNotFound
	}
	if err != nil {
		return p, fmt.Errorf("economy: service: %w", err)
	}
	return p, nil
}

const agentServiceQuery = `SELECT ` + serviceProviderColumns + `, c.abilities, c.limit_minor, c.currency, c.created_at
	FROM agent_services c JOIN service_providers p ON p.id = c.provider_id
	WHERE c.workspace_id = $1 AND c.agent_id = $2 AND c.revoked_at IS NULL`

func scanAgentService(row pgx.Row) (AgentService, error) {
	var c AgentService
	p, err := scanServiceProvider(row, &c.Abilities, &c.LimitMinor, &c.Currency, &c.ConnectedAt)
	c.Service = p
	return c, err
}

// AgentServices is the connections in force of workspaceID's agent agentID, by the service's name.
func (s *DualTokenStore) AgentServices(ctx context.Context, workspaceID, agentID string) ([]AgentService, error) {
	if err := threadAgent(ctx, s.pool, workspaceID, agentID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, agentServiceQuery+` ORDER BY p.name, p.id`, workspaceID, agentID)
	if err != nil {
		return nil, fmt.Errorf("economy: agent services: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (AgentService, error) { return scanAgentService(row) })
}

const (
	agentServiceAtQuery       = agentServiceQuery + ` AND c.provider_id = $3`
	agentServiceAtLockedQuery = agentServiceAtQuery + ` FOR UPDATE OF c`
)

// agentService is the connection in force of agentID at providerID, or nil; FOR UPDATE inside a transaction.
func agentService(ctx context.Context, q pgxDB, workspaceID, agentID, providerID string, forUpdate bool) (*AgentService, error) {
	var row pgx.Row
	if forUpdate {
		row = q.QueryRow(ctx, agentServiceAtLockedQuery, workspaceID, agentID, providerID)
	} else {
		row = q.QueryRow(ctx, agentServiceAtQuery, workspaceID, agentID, providerID)
	}
	c, err := scanAgentService(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("economy: agent service: %w", err)
	}
	return &c, nil
}

// normalServiceGrant checks g against what p offers and what may be granted today, and returns it with search in it,
// each ability once and in the order they are shown.
func normalServiceGrant(p ServiceProvider, g ServiceGrant) (ServiceGrant, error) {
	if p.Status != "live" {
		return g, fmt.Errorf("%w: %s has no door for agents yet. Talyvor only uses a service's official door", ErrServiceNotYet, p.Name)
	}
	want := map[string]bool{ServiceSearch: true}
	for _, a := range g.Abilities {
		if !slices.Contains(serviceAbilities, a) {
			return g, fmt.Errorf("%w: %q is not an ability; they are search, book, change and cancel", ErrServiceGrant, a)
		}
		if !slices.Contains(p.Abilities, a) {
			return g, fmt.Errorf("%w: %s does not offer %s", ErrServiceGrant, p.Name, a)
		}
		if !serviceAbilitiesNow[a] {
			return g, fmt.Errorf("%w: an agent can only search and book at a service until changes and cancellations open", ErrServiceNotYet)
		}
		want[a] = true
	}
	out := ServiceGrant{LimitMinor: g.LimitMinor, Currency: strings.ToUpper(g.Currency)}
	for _, a := range serviceAbilities {
		if want[a] {
			out.Abilities = append(out.Abilities, a)
		}
	}
	if out.LimitMinor <= 0 {
		return out, fmt.Errorf("%w: limit_minor, the most for one booking, must be above 0", ErrServiceGrant)
	}
	if !serviceCurrencies[out.Currency] {
		return out, fmt.Errorf("%w: currency must be GBP, EUR or USD", ErrServiceGrant)
	}
	return out, nil
}

// serviceGrantWidens reports whether g gives more than cur: a first connection, a new ability, a higher limit or
// another currency.
func serviceGrantWidens(cur *AgentService, g ServiceGrant) bool {
	if cur == nil || cur.Currency != g.Currency || g.LimitMinor > cur.LimitMinor {
		return true
	}
	for _, a := range g.Abilities {
		if !slices.Contains(cur.Abilities, a) {
			return true
		}
	}
	return false
}

func serviceGrantSame(cur *AgentService, g ServiceGrant) bool {
	return cur != nil && cur.Currency == g.Currency && cur.LimitMinor == g.LimitMinor && slices.Equal(cur.Abilities, g.Abilities)
}

// serviceGrantPurpose names the challenge connecting or widening agentID at providerID to exactly g is signed over.
func serviceGrantPurpose(agentID, providerID string, g ServiceGrant) string {
	return fmt.Sprintf("service:%s:%s:%s:%d:%s", agentID, providerID, strings.Join(g.Abilities, "+"), g.LimitMinor, g.Currency)
}

// ServiceGrantChallenge says whether giving agentID exactly g at providerID widens what it holds there, and issues the
// challenge that is signed over, with the workspace's passkeys that may sign it.
func (s *DualTokenStore) ServiceGrantChallenge(ctx context.Context, workspaceID, agentID, providerID string, g ServiceGrant) (widens bool, challenge string, credentialIDs []string, err error) {
	if err := threadAgent(ctx, s.pool, workspaceID, agentID); err != nil {
		return false, "", nil, err
	}
	p, err := serviceProvider(ctx, s.pool, providerID)
	if err != nil {
		return false, "", nil, err
	}
	if g, err = normalServiceGrant(p, g); err != nil {
		return false, "", nil, err
	}
	cur, err := agentService(ctx, s.pool, workspaceID, agentID, providerID, false)
	if err != nil {
		return false, "", nil, err
	}
	challenge, credentialIDs, err = s.agentChallenge(ctx, workspaceID, agentID, serviceGrantPurpose(agentID, providerID, g))
	return serviceGrantWidens(cur, g), challenge, credentialIDs, err
}

// GrantAgentService gives workspaceID's agent agentID exactly g at providerID: a first connection, a wider one or a
// narrower one. One that widens takes a's assertion over ServiceGrantChallenge's challenge once the workspace has a
// key, and is refused while it is locked down; one that narrows applies at once.
func (s *DualTokenStore) GrantAgentService(ctx context.Context, workspaceID, agentID, providerID string, g ServiceGrant, a *passkey.Assertion) (AgentService, error) {
	var out AgentService
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockAgent(ctx, tx, workspaceID, agentID); err != nil {
		return out, err
	}
	if err := requireNotArchived(ctx, tx, agentID); err != nil {
		return out, fmt.Errorf("%w: an archived agent connects to no service", ErrServiceGrant)
	}
	p, err := serviceProvider(ctx, tx, providerID)
	if err != nil {
		return out, err
	}
	if g, err = normalServiceGrant(p, g); err != nil {
		return out, err
	}
	cur, err := agentService(ctx, tx, workspaceID, agentID, providerID, true)
	if err != nil {
		return out, err
	}
	if serviceGrantSame(cur, g) {
		return *cur, nil
	}
	if serviceGrantWidens(cur, g) {
		if err := refuseIfLockedDown(ctx, tx, workspaceID); err != nil {
			return out, err
		}
		if err := s.authorizeLooserTx(ctx, tx, workspaceID, serviceGrantPurpose(agentID, providerID, g), a, ErrPasskeyRequired); err != nil { // B71.1
			return out, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_services SET revoked_at = now()
		WHERE workspace_id = $1 AND agent_id = $2 AND provider_id = $3 AND revoked_at IS NULL`, workspaceID, agentID, providerID); err != nil {
		return out, fmt.Errorf("economy: agent service: %w", err)
	}
	out = AgentService{Service: p, Abilities: g.Abilities, LimitMinor: g.LimitMinor, Currency: g.Currency}
	if err := tx.QueryRow(ctx, `INSERT INTO agent_services (workspace_id, agent_id, provider_id, abilities, limit_minor, currency)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING created_at`, workspaceID, agentID, providerID, g.Abilities, g.LimitMinor, g.Currency).Scan(&out.ConnectedAt); err != nil {
		return out, fmt.Errorf("economy: agent service: %w", err)
	}
	return out, tx.Commit(ctx)
}

// RevokeAgentService disconnects workspaceID's agent agentID from providerID, at once. Disconnecting a service it does
// not hold changes nothing.
func (s *DualTokenStore) RevokeAgentService(ctx context.Context, workspaceID, agentID, providerID string) error {
	if err := threadAgent(ctx, s.pool, workspaceID, agentID); err != nil {
		return err
	}
	if _, err := serviceProvider(ctx, s.pool, providerID); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `UPDATE agent_services SET revoked_at = now()
		WHERE workspace_id = $1 AND agent_id = $2 AND provider_id = $3 AND revoked_at IS NULL`, workspaceID, agentID, providerID); err != nil {
		return fmt.Errorf("economy: agent service: %w", err)
	}
	return nil
}

// TellMeWhen keeps workspaceID's ask to be told when providerID opens, once; a service already open needs none.
func (s *DualTokenStore) TellMeWhen(ctx context.Context, workspaceID, providerID string) (ServiceProvider, error) {
	p, err := serviceProvider(ctx, s.pool, providerID)
	if err != nil {
		return p, err
	}
	if p.Status == "live" {
		return p, fmt.Errorf("%w: %s is open already", ErrServiceGrant, p.Name)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO service_tell_me_when (workspace_id, provider_id) VALUES ($1, $2)
		ON CONFLICT (workspace_id, provider_id) DO NOTHING`, workspaceID, providerID); err != nil {
		return p, fmt.Errorf("economy: tell me when: %w", err)
	}
	p.TellMeWhen = true
	return p, nil
}

// AuthorizeServiceCall lets workspaceID's agent agentID use ability at providerID only where its owner said so: the
// connection in force, which it returns. ErrServiceNotYet for a service with no door yet or an ability not open yet,
// ErrServiceNotGranted for a service or an ability the agent was not given.
func (s *DualTokenStore) AuthorizeServiceCall(ctx context.Context, workspaceID, agentID, providerID, ability string) (AgentService, error) {
	p, err := serviceProvider(ctx, s.pool, providerID)
	if err != nil {
		return AgentService{}, err
	}
	if p.Status != "live" || !serviceAbilitiesNow[ability] {
		return AgentService{}, fmt.Errorf("%w: %s at %s", ErrServiceNotYet, ability, p.Name)
	}
	cur, err := agentService(ctx, s.pool, workspaceID, agentID, providerID, false)
	if err != nil {
		return AgentService{}, err
	}
	if cur == nil || !slices.Contains(cur.Abilities, ability) {
		return AgentService{}, ErrServiceNotGranted
	}
	return *cur, nil
}

// serviceSuggestionEvery is how long one suggestion of a service stands before the agent may show it again.
const serviceSuggestionEvery = time.Hour

// SuggestServiceConnect shows workspaceID's owner providerID to connect, as a card in agentID's thread. It grants
// nothing. The same service shown in the last hour answers the card already there.
func (s *DualTokenStore) SuggestServiceConnect(ctx context.Context, workspaceID, agentID, providerID string) (ServiceSuggestion, error) {
	var out ServiceSuggestion
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockAgent(ctx, tx, workspaceID, agentID); err != nil {
		return out, err
	}
	p, err := serviceProvider(ctx, tx, providerID)
	if err != nil {
		return out, err
	}
	var id int64
	err = tx.QueryRow(ctx, `SELECT id, created_at FROM agent_service_suggestions
		WHERE workspace_id = $1 AND agent_id = $2 AND provider_id = $3 AND created_at > now() - make_interval(secs => $4)
		ORDER BY created_at DESC, id DESC LIMIT 1`, workspaceID, agentID, providerID, serviceSuggestionEvery.Seconds()).Scan(&id, &out.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `INSERT INTO agent_service_suggestions (workspace_id, agent_id, provider_id) VALUES ($1, $2, $3)
			RETURNING id, created_at`, workspaceID, agentID, providerID).Scan(&id, &out.CreatedAt)
	}
	if err != nil {
		return out, fmt.Errorf("economy: service suggestion: %w", err)
	}
	if out.Connection, err = agentService(ctx, tx, workspaceID, agentID, providerID, false); err != nil {
		return out, err
	}
	out.ID, out.Service = fmt.Sprint(id), p
	return out, tx.Commit(ctx)
}
