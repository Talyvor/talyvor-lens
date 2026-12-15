package main

import (
	"context"
	"encoding/csv"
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
	wsrole "github.com/talyvor/lens/internal/workspace/role"
)

// B28.341 — B28.69's DONE line from Lens alone: the owner funds an agent through the funding route, and the audit
// log, as JSON and as CSV, holds exactly one row for that entry, naming the person who funded and the entry's id,
// on a chain that verifies. Another workspace's fund is not in it, and a Finance role session may not read it.
func TestB28341_AFundWritesOneAuditRowNamingTheUserAndTheEntry(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, other = "ws-b28341-audit", "ws-b28341-other"
	confirmedAccounts(t, pool, ws, other)
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetAccountPartners(partners.NewRegistry(nil))
	store.SetScreener(screening.NewScreener(pool, partners.NewRegistry(nil)))

	r := chi.NewRouter()
	mountMoneyAccountRoutes(r, store)
	mountMoneyAuditRoutes(r, store)
	call := func(as *auth.AuthContext, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), as))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	owner := func(w string) *auth.AuthContext {
		return &auth.AuthContext{WorkspaceID: w, AuthMethod: auth.MethodJWT, UserID: "person-" + w, Scopes: []string{auth.ScopeKeys}}
	}
	fund := func(w string) economy.AgentFunding {
		t.Helper()
		company, err := store.OpenCurrencyAccount(ctx, w, "", "GBP", "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.AddTestMoney(ctx, w, company.ID, 50_00, "b28341-in"); err != nil {
			t.Fatal(err)
		}
		agent, err := store.CreateAgent(ctx, w, "Buyer", "owner")
		if err != nil {
			t.Fatal(err)
		}
		account, err := store.OpenCurrencyAccount(ctx, w, agent.ID, "GBP", "test")
		if err != nil {
			t.Fatal(err)
		}
		res := call(owner(w), http.MethodPost, "/v1/money/accounts/"+account.ID+"/funding",
			`{"direction": "to_agent", "amount_minor": 1200, "idempotency_key": "b28341-fund", "funding": "test"}`)
		var f economy.AgentFunding
		if res.Code != http.StatusCreated || json.Unmarshal(res.Body.Bytes(), &f) != nil || f.Entry.ID == "" {
			t.Fatalf("fund = %d %s; want 201 with the entry", res.Code, res.Body.String())
		}
		return f
	}
	f := fund(ws)
	theirs := fund(other)

	res := call(owner(ws), http.MethodGet, "/v1/money/audit-log", "")
	var log struct {
		Entries  []economy.WalletAuditRow `json:"entries"`
		Verified bool                     `json:"verified"`
		Broken   string                   `json:"broken"`
	}
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &log) != nil {
		t.Fatalf("audit log = %d %s; want 200", res.Code, res.Body.String())
	}
	wantBy := "jwt:user:person-" + ws
	var rows []economy.WalletAuditRow
	for _, e := range log.Entries {
		if e.EntryID == theirs.Entry.ID {
			t.Errorf("the audit log holds another workspace's entry %s", e.EntryID)
		}
		if e.EntryID == f.Entry.ID {
			rows = append(rows, e)
		}
	}
	if len(rows) != 1 || rows[0].By != wantBy || rows[0].Kind != "agent.agent_funding" || !log.Verified {
		t.Fatalf("audit rows for entry %s = %+v (verified %v %q); want exactly one agent.agent_funding row by %q on a chain that verifies",
			f.Entry.ID, rows, log.Verified, log.Broken, wantBy)
	}

	res = call(owner(ws), http.MethodGet, "/v1/money/audit-log?format=csv", "")
	if res.Code != http.StatusOK || res.Header().Get("Content-Disposition") != `attachment; filename="talyvor-audit-log.csv"` {
		t.Fatalf("audit log CSV = %d %q; want 200, talyvor-audit-log.csv", res.Code, res.Header().Get("Content-Disposition"))
	}
	recs, err := csv.NewReader(res.Body).ReadAll()
	if err != nil || len(recs) != len(log.Entries)+1 {
		t.Fatalf("CSV has %d records (%v); want a header and one row per JSON entry, %d", len(recs), err, len(log.Entries))
	}
	col := map[string]int{}
	for i, h := range recs[0] {
		col[h] = i
	}
	matched := 0
	for _, rec := range recs[1:] {
		if rec[col["entry_id"]] == f.Entry.ID {
			matched++
			if rec[col["by"]] != wantBy || rec[col["kind"]] != "agent.agent_funding" {
				t.Errorf("CSV row = %v; want by %q, kind agent.agent_funding", rec, wantBy)
			}
		}
	}
	if matched != 1 {
		t.Errorf("CSV holds %d rows for entry %s; want exactly one", matched, f.Entry.ID)
	}

	finance := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "finance-person", Role: wsrole.Finance, Scopes: auth.RoleScopes}
	if res := call(finance, http.MethodGet, "/v1/money/audit-log", ""); res.Code != http.StatusForbidden {
		t.Errorf("a Finance role session reads the audit log: %d %s; want 403", res.Code, res.Body.String())
	}
}
