package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/screening"
)

// B28.310 — the owner gives an agent a £300.00 budget to book a venue, for an hour. The company's GBP account pays it
// in; the agent spends £120.00 of it and is also paid £50.00 that is not the budget's. At the hour, one entry returns
// the £180.00 left — not the agent's whole £230.00 — from the agent's account to the company's, and its postings sum to
// zero. Before the hour nothing moves, and running it again, or the owner ending it after, moves nothing more.
func TestMoneyTaskBudgets_AtExpiryOneBalancedReturnOfTheUnspentAmount(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b28310-task-budgets"
	registry := partners.NewRegistry(nil)
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetAccountPartners(registry)
	store.SetScreener(screening.NewScreener(pool, registry))
	agent, err := store.CreateAgent(ctx, ws, "Planner", "owner")
	if err != nil {
		t.Fatal(err)
	}
	company, err := store.OpenCurrencyAccount(ctx, ws, "", "GBP", "test")
	if err != nil {
		t.Fatal(err)
	}
	agentAcct, err := store.OpenCurrencyAccount(ctx, ws, agent.ID, "GBP", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddTestMoney(ctx, ws, company.ID, 100000, "seed"); err != nil {
		t.Fatal(err)
	}

	r := chi.NewRouter()
	mountMoneyTaskBudgetRoutes(r, store)
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	call := func(method, path, body string, out any) int {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), owner))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		_ = json.Unmarshal(w.Body.Bytes(), out)
		return w.Code
	}
	ends := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	var b economy.MoneyTaskBudget
	if code := call(http.MethodPost, "/v1/money/task-budgets", `{"agent_id":"`+agent.ID+`","task":"Book the venue","currency":"GBP","amount_minor":30000,"expires_at":"`+
		ends.Format(time.RFC3339)+`","idempotency_key":"venue"}`, &b); code != http.StatusOK || b.Status != "active" || b.FundEntryID == "" {
		t.Fatalf("set task budget: %d %+v", code, b)
	}
	var again economy.MoneyTaskBudget
	if code := call(http.MethodPost, "/v1/money/task-budgets", `{"agent_id":"`+agent.ID+`","task":"Book the venue","currency":"GBP","amount_minor":30000,"expires_at":"`+
		ends.Format(time.RFC3339)+`","idempotency_key":"venue"}`, &again); code != http.StatusOK || again.ID != b.ID {
		t.Fatalf("the same budget asked for again: %d %+v; want %s", code, again, b.ID)
	}

	var partner string
	if err := pool.QueryRow(ctx, `SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'partner'`, ws).Scan(&partner); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PostMoney(ctx, economy.MoneyEntry{WorkspaceID: ws, Capability: economy.CapabilityPaymentsOut, Kind: "test_spend",
		IdempotencyKey: "venue-deposit", Funding: economy.FundingTest, Counterparty: "Test venue", Postings: []economy.MoneyPosting{
			{AccountID: agentAcct.ID, AmountMinor: -12000}, {AccountID: partner, AmountMinor: 12000}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PostMoney(ctx, economy.MoneyEntry{WorkspaceID: ws, Capability: economy.CapabilityCurrencyAccounts, Kind: "test_top_up",
		IdempotencyKey: "not-the-budget", Funding: economy.FundingTest, Postings: []economy.MoneyPosting{
			{AccountID: company.ID, AmountMinor: -5000}, {AccountID: agentAcct.ID, AmountMinor: 5000}}}); err != nil {
		t.Fatal(err)
	}

	if returned, refused, err := store.RunMoneyTaskBudgets(ctx, ends.Add(-time.Second)); err != nil || returned+refused != 0 {
		t.Fatalf("before the hour: returned %d refused %d, %v; want nothing", returned, refused, err)
	}
	if returned, _, err := store.RunMoneyTaskBudgets(ctx, ends); err != nil || returned != 1 {
		t.Fatalf("at the hour: returned %d, %v; want 1", returned, err)
	}
	if returned, refused, err := store.RunMoneyTaskBudgets(ctx, ends.Add(time.Minute)); err != nil || returned+refused != 0 {
		t.Fatalf("again: returned %d refused %d, %v; want nothing", returned, refused, err)
	}
	var ended economy.MoneyTaskBudget
	if code := call(http.MethodPost, "/v1/money/task-budgets/"+b.ID+"/end", "", &ended); code != http.StatusOK || ended.ReturnEntryID == "" {
		t.Fatalf("ended after it returned: %d %+v", code, ended)
	}

	// The ledger: one task_budget_return entry, on the two accounts, summing to zero.
	rows, err := pool.Query(ctx, `SELECT e.id, p.account_id, p.amount_minor FROM money_entries e JOIN money_postings p ON p.entry_id = e.id
		WHERE e.workspace_id = $1 AND e.kind = 'task_budget_return' ORDER BY p.line`, ws)
	if err != nil {
		t.Fatal(err)
	}
	entries, postings, sum := map[string]bool{}, map[string]int64{}, int64(0)
	for rows.Next() {
		var id, account string
		var amount int64
		if err := rows.Scan(&id, &account, &amount); err != nil {
			t.Fatal(err)
		}
		entries[id], postings[account], sum = true, postings[account]+amount, sum+amount
	}
	rows.Close()
	if len(entries) != 1 || sum != 0 || postings[agentAcct.ID] != -18000 || postings[company.ID] != 18000 || !entries[ended.ReturnEntryID] {
		t.Errorf("return entries %v, postings %v summing to %d; want one entry, agent -18000 and company +18000, summing to 0", entries, postings, sum)
	}
	for account, want := range map[string]int64{company.ID: 83000, agentAcct.ID: 5000} {
		if got, err := store.Balance(ctx, ws, account); err != nil || got.TestMinor != want {
			t.Errorf("%s holds %d test pence (%v); want %d", account, got.TestMinor, err, want)
		}
	}

	var list struct {
		TaskBudgets []economy.MoneyTaskBudget `json:"task_budgets"`
	}
	if code := call(http.MethodGet, "/v1/money/task-budgets?agent_id="+agent.ID, "", &list); code != http.StatusOK || len(list.TaskBudgets) != 1 {
		t.Fatalf("list: %d %+v", code, list)
	}
	if got := list.TaskBudgets[0]; got.Status != "returned" || got.SpentMinor != 12000 || got.ReturnedMinor != 18000 || got.Task != "Book the venue" {
		t.Errorf("the budget as listed: %+v; want returned, 12000 spent, 18000 back", got)
	}
}

func taskBudgetStore(pool *pgxpool.Pool) *economy.DualTokenStore {
	registry := partners.NewRegistry(nil)
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetAccountPartners(registry)
	store.SetScreener(screening.NewScreener(pool, registry))
	return store
}

// taskBudgetWorkspace opens ws with an agent, the company's and the agent's GBP accounts, and £1,000.00 in the company's.
func taskBudgetWorkspace(t *testing.T, store *economy.DualTokenStore, ws string) (agentID string) {
	t.Helper()
	ctx := context.Background()
	agent, err := store.CreateAgent(ctx, ws, "Planner", "owner")
	if err != nil {
		t.Fatal(err)
	}
	company, err := store.OpenCurrencyAccount(ctx, ws, "", "GBP", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenCurrencyAccount(ctx, ws, agent.ID, "GBP", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddTestMoney(ctx, ws, company.ID, 100000, "seed"); err != nil {
		t.Fatal(err)
	}
	return agent.ID
}

func taskBudgetCaller(t *testing.T, store *economy.DualTokenStore) func(who *auth.AuthContext, method, path, body string, out any) int {
	r := chi.NewRouter()
	mountMoneyTaskBudgetRoutes(r, store)
	return func(who *auth.AuthContext, method, path, body string, out any) int {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if out != nil {
			_ = json.Unmarshal(w.Body.Bytes(), out)
		}
		return w.Code
	}
}

// B28.310 review (1): an idempotency key already used for one budget, sent with another agent, task, currency, amount,
// end or funding, is refused with 409 and pays nothing; it is never answered with the budget the key first set.
func TestMoneyTaskBudgets_ReusedKeyWithAnotherBudgetIsRefused(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b28310-key-reused"
	store := taskBudgetStore(pool)
	agentID := taskBudgetWorkspace(t, store, ws)
	second, err := store.CreateAgent(ctx, ws, "Booker", "owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenCurrencyAccount(ctx, ws, second.ID, "GBP", "test"); err != nil {
		t.Fatal(err)
	}
	other := second.ID
	call := taskBudgetCaller(t, store)
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	ends := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	body := func(agent, task, currency string, amount int, end time.Time, funding string) string {
		return `{"agent_id":"` + agent + `","task":"` + task + `","currency":"` + currency + `","amount_minor":` + strconv.Itoa(amount) +
			`,"expires_at":"` + end.Format(time.RFC3339) + `","funding":"` + funding + `","idempotency_key":"venue"}`
	}
	var b economy.MoneyTaskBudget
	if code := call(owner, http.MethodPost, "/v1/money/task-budgets", body(agentID, "Book the venue", "GBP", 30000, ends, "test"), &b); code != http.StatusOK {
		t.Fatalf("set task budget: %d %+v", code, b)
	}
	if code := call(owner, http.MethodPost, "/v1/money/task-budgets", body(agentID, "Book the venue", "GBP", 30000, ends, "test"), nil); code != http.StatusOK {
		t.Fatalf("the same budget again: %d; want 200", code)
	}
	for name, again := range map[string]string{
		"agent":    body(other, "Book the venue", "GBP", 30000, ends, "test"),
		"task":     body(agentID, "Book the hotel", "GBP", 30000, ends, "test"),
		"currency": body(agentID, "Book the venue", "EUR", 30000, ends, "test"),
		"amount":   body(agentID, "Book the venue", "GBP", 40000, ends, "test"),
		"end":      body(agentID, "Book the venue", "GBP", 30000, ends.Add(time.Hour), "test"),
		"funding":  body(agentID, "Book the venue", "GBP", 30000, ends, "live"),
	} {
		if code := call(owner, http.MethodPost, "/v1/money/task-budgets", again, nil); code != http.StatusConflict {
			t.Errorf("the key reused with another %s: %d; want 409", name, code)
		}
	}
	var funded int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM money_entries WHERE workspace_id = $1 AND kind = 'task_budget'`, ws).Scan(&funded); err != nil || funded != 1 {
		t.Errorf("task_budget entries: %d (%v); want 1", funded, err)
	}
}

// B28.310 review (2): a second workspace's owner never reaches the first's budgets: 404 reading or ending one, an empty
// list, and 409 setting a budget for the first workspace's agent, with nothing paid.
func TestMoneyTaskBudgets_AnotherWorkspaceIsRefused(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, ws2 = "ws-b28310-first", "ws-b28310-second"
	store := taskBudgetStore(pool)
	agentID := taskBudgetWorkspace(t, store, ws)
	taskBudgetWorkspace(t, store, ws2)
	call := taskBudgetCaller(t, store)
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	stranger := &auth.AuthContext{WorkspaceID: ws2, AuthMethod: auth.MethodJWT, UserID: "owner2", Scopes: []string{auth.ScopeKeys}}
	set := `{"agent_id":"` + agentID + `","task":"Book the venue","currency":"GBP","amount_minor":30000,"expires_at":"` +
		time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`
	var b economy.MoneyTaskBudget
	if code := call(owner, http.MethodPost, "/v1/money/task-budgets", set, &b); code != http.StatusOK {
		t.Fatalf("set task budget: %d %+v", code, b)
	}
	if code := call(stranger, http.MethodGet, "/v1/money/task-budgets/"+b.ID, "", nil); code != http.StatusNotFound {
		t.Errorf("another workspace reads the budget: %d; want 404", code)
	}
	if code := call(stranger, http.MethodPost, "/v1/money/task-budgets/"+b.ID+"/end", "", nil); code != http.StatusNotFound {
		t.Errorf("another workspace ends the budget: %d; want 404", code)
	}
	var list struct {
		TaskBudgets []economy.MoneyTaskBudget `json:"task_budgets"`
	}
	if code := call(stranger, http.MethodGet, "/v1/money/task-budgets", "", &list); code != http.StatusOK || len(list.TaskBudgets) != 0 {
		t.Errorf("another workspace lists: %d %+v; want 200 and none", code, list)
	}
	if code := call(stranger, http.MethodPost, "/v1/money/task-budgets", set, nil); code != http.StatusConflict {
		t.Errorf("another workspace funds the first's agent: %d; want 409", code)
	}
	var mine economy.MoneyTaskBudget
	if code := call(owner, http.MethodGet, "/v1/money/task-budgets/"+b.ID, "", &mine); code != http.StatusOK || mine.Status != "active" {
		t.Errorf("the owner reads it after: %d %+v; want it still active", code, mine)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM money_entries WHERE workspace_id = $1 AND kind IN ('task_budget', 'task_budget_return')`, ws2).Scan(&n); err != nil || n != 0 {
		t.Errorf("entries in the second workspace: %d (%v); want 0", n, err)
	}
}

// B28.310 review (3): an agent's own key is not its owner: 403 on every task-budget route.
func TestMoneyTaskBudgets_AnAgentsOwnKeyIsRefused(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	const ws = "ws-b28310-agent-key"
	store := taskBudgetStore(pool)
	agentID := taskBudgetWorkspace(t, store, ws)
	call := taskBudgetCaller(t, store)
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	agentKey := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-planner", Scopes: []string{auth.ScopeProxy}}
	set := `{"agent_id":"` + agentID + `","task":"Book the venue","currency":"GBP","amount_minor":30000,"expires_at":"` +
		time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`
	var b economy.MoneyTaskBudget
	if code := call(owner, http.MethodPost, "/v1/money/task-budgets", set, &b); code != http.StatusOK {
		t.Fatalf("set task budget: %d %+v", code, b)
	}
	for _, route := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/money/task-budgets", set},
		{http.MethodGet, "/v1/money/task-budgets", ""},
		{http.MethodGet, "/v1/money/task-budgets/" + b.ID, ""},
		{http.MethodPost, "/v1/money/task-budgets/" + b.ID + "/end", ""},
	} {
		if code := call(agentKey, route.method, route.path, route.body, nil); code != http.StatusForbidden {
			t.Errorf("the agent's own key on %s %s: %d; want 403", route.method, route.path, code)
		}
	}
}
