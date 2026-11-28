package economy

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// sandbox_agents.go — B28.345 (the Lens side of B28.75): ONE CLICK GIVES THE OWNER A SANDBOX AGENT WITH TEST MONEY.
//
// The owner names a currency, an amount and a key. Lens makes an agent called SandboxAgentName, marked sandbox, opens
// its account in that currency (and the company's, when it has none) and gives it the amount in test money, through
// the two moves an owner makes by hand: a payment in from the Test partner into the company's account (AddTestMoney),
// then from the company's account to the agent's (MoveAgentMoney), both funding test. Nothing live moves, so every
// live balance is what it was; the company's test balance is too, since what came in went on to the agent. The same
// key again finds the same agent and moves nothing twice, and one that stopped part way finishes where it stopped; the
// same key with another currency or amount is ErrIdempotencyKeyReused, before anything opens or moves.

// SandboxAgentName is the name of the agent CreateSandboxAgent makes.
const SandboxAgentName = "Sandbox agent"

// ErrSandboxAgent: a sandbox agent asked for in a currency, an amount or with a key it cannot have.
var ErrSandboxAgent = errors.New("economy: invalid sandbox agent")

// SandboxAgent is what CreateSandboxAgent made: the agent, its account holding the test money, and the move that
// put the money there.
type SandboxAgent struct {
	Agent   Agent           `json:"agent"`
	Account CurrencyAccount `json:"account"`
	Funding AgentFunding    `json:"funding"`
}

// CreateSandboxAgent gives workspaceID a sandbox agent owned by ownerUserID, with amountMinor of test money in its
// account in currency (GBP, EUR or USD), once per key.
func (s *DualTokenStore) CreateSandboxAgent(ctx context.Context, workspaceID, ownerUserID, currency string, amountMinor int64,
	key string) (SandboxAgent, error) {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	key = strings.TrimSpace(key)
	switch {
	case currency != CurrencyGBP && currency != CurrencyEUR && currency != CurrencyUSD:
		return SandboxAgent{}, fmt.Errorf("%w: its account is in GBP, EUR or USD, not %q", ErrSandboxAgent, currency)
	case amountMinor <= 0:
		return SandboxAgent{}, fmt.Errorf("%w: it needs a positive amount_minor", ErrSandboxAgent)
	case key == "":
		return SandboxAgent{}, fmt.Errorf("%w: it needs an idempotency_key", ErrSandboxAgent)
	}
	agent, err := s.sandboxAgent(ctx, workspaceID, ownerUserID, currency, amountMinor, key)
	if err != nil {
		return SandboxAgent{}, err
	}
	company, err := s.openAccountIn(ctx, workspaceID, "", currency)
	if err != nil {
		return SandboxAgent{}, err
	}
	account, err := s.openAccountIn(ctx, workspaceID, agent.ID, currency)
	if err != nil {
		return SandboxAgent{}, err
	}
	moveKey := "sandbox_agent:" + agent.ID
	if _, err := s.AddTestMoney(ctx, workspaceID, company.ID, amountMinor, moveKey); err != nil {
		return SandboxAgent{}, err
	}
	funding, err := s.MoveAgentMoney(ctx, workspaceID, account.ID, ToAgent, amountMinor, FundingTest, moveKey, ownerUserID)
	if err != nil {
		return SandboxAgent{}, err
	}
	if account, err = currencyAccount(ctx, s.pool, workspaceID, account.ID); err != nil {
		return SandboxAgent{}, err
	}
	return SandboxAgent{Agent: agent, Account: account, Funding: funding}, nil
}

// sandboxAgent is workspaceID's sandbox agent made under key, made now when there is none; one made under key in
// another currency or with another amount is ErrIdempotencyKeyReused.
func (s *DualTokenStore) sandboxAgent(ctx context.Context, workspaceID, ownerUserID, currency string, amountMinor int64,
	key string) (Agent, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Agent{}, fmt.Errorf("economy: sandbox agent: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockWorkspaceAgents(ctx, tx, workspaceID); err != nil {
		return Agent{}, err
	}
	var id, madeCurrency string
	var madeAmount int64
	err = tx.QueryRow(ctx, `SELECT id, sandbox_currency, sandbox_amount_minor FROM agent_accounts WHERE workspace_id = $1 AND sandbox_key = $2`,
		workspaceID, key).Scan(&id, &madeCurrency, &madeAmount)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Agent{}, fmt.Errorf("economy: sandbox agent: %w", err)
	}
	if id != "" && (madeCurrency != currency || madeAmount != amountMinor) {
		return Agent{}, fmt.Errorf("%w: this key made a sandbox agent with %d in %s", ErrIdempotencyKeyReused, madeAmount, madeCurrency)
	}
	if id == "" {
		wsKind, err := workspaceMoneyKind(ctx, tx, workspaceID)
		if err != nil {
			return Agent{}, err
		}
		kind := agentKindOf(wsKind)
		a, err := createAgentTx(ctx, tx, workspaceID, SandboxAgentName, ownerUserID, kind, currency, AgentLook{})
		if err != nil {
			return Agent{}, err
		}
		if _, err := tx.Exec(ctx, `UPDATE agent_accounts SET sandbox_key = $2, sandbox_currency = $3, sandbox_amount_minor = $4 WHERE id = $1`,
			a.ID, key, currency, amountMinor); err != nil {
			return Agent{}, fmt.Errorf("economy: sandbox agent: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return Agent{}, fmt.Errorf("economy: sandbox agent: %w", err)
		}
		s.openNewAgentWallet(ctx, workspaceID, a.ID, kind, currency)
		id = a.ID
	} else if err := tx.Commit(ctx); err != nil {
		return Agent{}, fmt.Errorf("economy: sandbox agent: %w", err)
	}
	book, err := s.AgentBook(ctx, workspaceID)
	if err != nil {
		return Agent{}, err
	}
	for _, a := range book.Agents {
		if a.ID == id {
			return a, nil
		}
	}
	return Agent{}, ErrAgentNotFound
}

// openAccountIn is workspaceID's open account in currency — the company's, or with agentID that agent's — opened now
// for test money when there is none.
func (s *DualTokenStore) openAccountIn(ctx context.Context, workspaceID, agentID, currency string) (CurrencyAccount, error) {
	find := func() (string, error) {
		var id string
		err := s.pool.QueryRow(ctx, `SELECT id FROM money_accounts WHERE workspace_id = $1 AND currency = $2 AND status = 'open'
			AND ((NULLIF($3, '') IS NULL AND purpose = 'company') OR (agent_id = NULLIF($3, '') AND purpose = 'agent'))
			ORDER BY created_at LIMIT 1`, workspaceID, currency, agentID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return id, err
	}
	id, err := find()
	if err != nil {
		return CurrencyAccount{}, fmt.Errorf("economy: sandbox agent: %w", err)
	}
	if id == "" {
		a, err := s.OpenCurrencyAccount(ctx, workspaceID, agentID, currency, FundingTest)
		if !errors.Is(err, ErrCurrencyAccountExists) {
			return a, err
		}
		if id, err = find(); err != nil { // opened at the same time by another request
			return CurrencyAccount{}, fmt.Errorf("economy: sandbox agent: %w", err)
		}
	}
	return currencyAccount(ctx, s.pool, workspaceID, id)
}
