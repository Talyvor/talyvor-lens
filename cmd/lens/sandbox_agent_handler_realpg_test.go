package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/screening"
)

// B28.345 — one click makes a sandbox agent with €25.00 of test money, read off the ledger: every posting the click
// wrote is funding test, the workspace's live balances are what they were and the company's test balance too, the
// agent reads sandbox in the agent book, and the same click again makes no second agent and moves nothing twice. A
// member who is not owner or admin is 403, and a currency it cannot have is 400 and makes nothing.
func TestSandboxAgent_OneClickTestMoneyMarkedSandboxRealBalanceUnchanged(t *testing.T) {
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b28345-sandbox"
	confirmedAccounts(t, pool, ws)
	registry := partners.NewRegistry(nil)
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetAccountPartners(registry)
	store.SetScreener(screening.NewScreener(pool, registry))
	company, err := store.OpenCurrencyAccount(ctx, ws, "", "EUR", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddTestMoney(ctx, ws, company.ID, 7000, "before"); err != nil {
		t.Fatal(err)
	}

	r := chi.NewRouter()
	mountMoneyAccountRoutes(r, store)
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	member := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "member", Role: "member"}
	click := func(as *auth.AuthContext, body string) (int, economy.SandboxAgent) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/money/sandbox-agent", strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), as))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out economy.SandboxAgent
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	var postingsBefore int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM money_postings p JOIN money_entries e ON e.id = p.entry_id WHERE e.workspace_id = $1`,
		ws).Scan(&postingsBefore); err != nil {
		t.Fatal(err)
	}
	ledger := func() (live, companyTest, agents int64, liveOrUntaggedPostings int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT
			COALESCE((SELECT sum(b.balance_minor) FROM money_account_balances b JOIN money_accounts a ON a.id = b.account_id
			          WHERE a.workspace_id = $1 AND b.funding = 'live'), 0)::bigint,
			COALESCE((SELECT balance_minor FROM money_account_balances WHERE account_id = $2 AND funding = 'test'), 0)::bigint,
			(SELECT count(*) FROM agent_accounts WHERE workspace_id = $1)::bigint,
			(SELECT count(*) FROM money_postings p JOIN money_entries e ON e.id = p.entry_id WHERE e.workspace_id = $1 AND p.funding <> 'test')::int`,
			ws, company.ID).Scan(&live, &companyTest, &agents, &liveOrUntaggedPostings); err != nil {
			t.Fatal(err)
		}
		return
	}
	liveBefore, testBefore, _, _ := ledger()

	if code, _ := click(member, `{"currency":"EUR","amount_minor":2500,"idempotency_key":"k"}`); code != http.StatusForbidden {
		t.Errorf("a member who is not owner or admin: %d; want 403", code)
	}
	if code, _ := click(owner, `{"currency":"JPY","amount_minor":2500,"idempotency_key":"k"}`); code != http.StatusBadRequest {
		t.Errorf("a currency it cannot have: %d; want 400", code)
	}
	if _, _, agents, _ := ledger(); agents != 0 {
		t.Fatalf("%d agents after the refusals; want none", agents)
	}

	code, made := click(owner, `{"currency":"EUR","amount_minor":2500,"idempotency_key":"k"}`)
	if code != http.StatusCreated || made.Agent.ID == "" || !made.Agent.Sandbox || made.Agent.Name != economy.SandboxAgentName ||
		made.Agent.OwnerUserID != "owner" {
		t.Fatalf("the click: %d %+v; want 201 and an agent marked sandbox, owned by the owner", code, made.Agent)
	}
	if made.Account.AgentID != made.Agent.ID || made.Account.Currency != "EUR" || made.Account.TestMinor != 2500 || made.Account.LiveMinor != 0 {
		t.Fatalf("its account: %+v; want the agent's EUR account holding 2500 test and 0 live", made.Account)
	}
	if made.Funding.Entry.Funding != economy.FundingTest || made.Funding.AgentBalanceMinor != 2500 {
		t.Fatalf("the move: %+v; want test funding, the agent holding 2500", made.Funding)
	}
	var agentPosted int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(sum(amount_minor), 0)::bigint FROM money_postings WHERE account_id = $1 AND funding = 'test'`,
		made.Account.ID).Scan(&agentPosted); err != nil {
		t.Fatal(err)
	}
	if agentPosted != 2500 {
		t.Fatalf("the agent account's test postings sum to %d; want 2500", agentPosted)
	}
	live, companyTest, agents, notTest := ledger()
	if live != liveBefore || companyTest != testBefore || agents != 1 || notTest != 0 {
		t.Fatalf("after the click: live %d (was %d), company test %d (was %d), %d agents, %d postings not test; "+
			"want live and the company's test balance unchanged, one agent, every posting test", live, liveBefore, companyTest, testBefore, agents, notTest)
	}
	book, err := store.AgentBook(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if len(book.Agents) != 1 || !book.Agents[0].Sandbox {
		t.Fatalf("the agent book: %+v; want the one agent, marked sandbox", book.Agents)
	}

	var postingsAfter int
	count := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM money_postings p JOIN money_entries e ON e.id = p.entry_id WHERE e.workspace_id = $1`,
			ws).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if postingsAfter = count(); postingsAfter != postingsBefore+4 {
		t.Fatalf("%d postings after the click, %d before; want the two entries' four", postingsAfter, postingsBefore)
	}
	code, again := click(owner, `{"currency":"EUR","amount_minor":2500,"idempotency_key":"k"}`)
	if code != http.StatusCreated || again.Agent.ID != made.Agent.ID || again.Funding.Entry.ID != made.Funding.Entry.ID || again.Account.TestMinor != 2500 {
		t.Fatalf("the same click again: %d %+v; want 201, the same agent and entry, still 2500", code, again)
	}
	if n := count(); n != postingsAfter {
		t.Fatalf("%d postings after the same click again; want %d", n, postingsAfter)
	}
	if _, _, agents, _ := ledger(); agents != 1 {
		t.Fatalf("%d agents after the same click again; want 1", agents)
	}
}
