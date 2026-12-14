package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/tenant"
)

// B28.311 — through the routes the suite calls, on a migrated schema: an owner gives an agent an end date. At it the
// sweep writes ONE withdraw entry of the agent's whole balance and pauses it, and the agent's next request is refused
// and writes no hold. A second pass moves nothing.
func TestAgentRoutes_AtItsEndDateAnAgentIsSweptInOneWithdrawAndItsNextRequestRefused(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-end-date"
	if _, err := pool.Exec(ctx, `INSERT INTO lxc_balances (workspace_id, balance, cash_backed_ulxc) VALUES ($1, 20000000, 20000000)`, ws); err != nil {
		t.Fatal(err)
	}
	store := economy.NewDualTokenStore(nil, pool, nil)
	keys := tenant.NewStore(pool)
	r := chi.NewRouter()
	mountAgentAccountRoutes(r, store, keys)
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), owner))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	base := "/v1/workspaces/" + ws + "/agents"
	isAt := func(v any, want time.Time) bool {
		s, _ := v.(string)
		got, err := time.Parse(time.RFC3339, s)
		return err == nil && got.Equal(want)
	}

	_, a := call(http.MethodPost, base, `{"name":"contractor"}`)
	agent := a["id"].(string)
	_, k := call(http.MethodPost, base+"/"+agent+"/keys", `{"name":"contractor key"}`)
	keyID := k["id"].(string)
	if code, out := call(http.MethodPost, base+"/"+agent+"/fund", `{"amount_ulxc":5000000}`); code != http.StatusOK {
		t.Fatalf("fund = %d %v", code, out)
	}

	// An end date in the past is refused; one in the future is set, listed, and can be cleared and set again.
	if code, out := call(http.MethodPatch, base+"/"+agent, `{"ends_at":"2020-01-01T00:00:00Z"}`); code != http.StatusBadRequest {
		t.Fatalf("an end date in the past = %d %v, want 400", code, out)
	}
	endsAt := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	code, out := call(http.MethodPatch, base+"/"+agent, `{"ends_at":"`+endsAt.Format(time.RFC3339)+`"}`)
	if code != http.StatusOK || !isAt(out["ends_at"], endsAt) {
		t.Fatalf("set the end date = %d %v, want ends_at %s", code, out, endsAt.Format(time.RFC3339))
	}
	if code, out := call(http.MethodPatch, base+"/"+agent, `{"ends_at":null}`); code != http.StatusOK || out["ends_at"] != nil {
		t.Fatalf("clear the end date = %d %v", code, out)
	}
	if code, out := call(http.MethodPatch, base+"/"+agent, `{"ends_at":"`+endsAt.Format(time.RFC3339)+`"}`); code != http.StatusOK {
		t.Fatalf("set the end date again = %d %v", code, out)
	}

	// Before the date the agent works, and the sweep leaves it be.
	if err := store.ReserveLXCForAgent(ctx, keyID, ws, "res-before", 1_000_000, economy.AgentDebitMeta{}); err != nil {
		t.Fatalf("a hold before the end date: %v", err)
	}
	if _, _, err := store.SettleLXCReservation(ctx, "res-before", 1_000_000, economy.AgentDebitMeta{}); err != nil {
		t.Fatal(err)
	}
	if ended, err := store.EndAgentsDue(ctx, time.Now()); err != nil || len(ended) != 0 {
		t.Fatalf("the sweep before the date ended %v, %v; want none", ended, err)
	}

	// At the date: one withdraw entry of the whole balance, 4 LXC, and the agent paused.
	ended, err := store.EndAgentsDue(ctx, endsAt)
	if err != nil || len(ended) != 1 || ended[0].AgentID != agent || ended[0].SweptULXC != 4_000_000 {
		t.Fatalf("the sweep at the date = %v, %v; want %s swept of 4000000", ended, err, agent)
	}
	type posting struct {
		account string
		amount  int64
	}
	withdraws := func() []posting {
		rows, err := pool.Query(ctx, `SELECT account, amount_ulxc FROM agent_postings WHERE workspace_id = $1 AND kind = 'withdraw' ORDER BY amount_ulxc`, ws)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ps []posting
		for rows.Next() {
			var p posting
			if err := rows.Scan(&p.account, &p.amount); err != nil {
				t.Fatal(err)
			}
			ps = append(ps, p)
		}
		return ps
	}
	if got, want := withdraws(), []posting{{"agent:" + agent, -4_000_000}, {"workspace", 4_000_000}}; len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("withdraw postings %v, want %v", got, want)
	}

	// The next request is refused, and writes no hold. Its balance is gone, so the hold is refused on it first; what
	// the agent's own work asks before it runs names the end date.
	if err := store.ReserveLXCForAgent(ctx, keyID, ws, "res-after", 100_000, economy.AgentDebitMeta{}); err == nil {
		t.Fatal("a hold after the end date was taken, want refused")
	}
	if err := store.AgentMayRun(ctx, ws, agent); !errors.Is(err, economy.ErrAgentRule) || !strings.Contains(err.Error(), "end date") {
		t.Fatalf("may the ended agent run = %v, want refused for its end date", err)
	}
	var holds int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_postings WHERE workspace_id = $1 AND ref = 'res-after'`, ws).Scan(&holds); err != nil {
		t.Fatal(err)
	}
	if holds != 0 {
		t.Fatalf("the ended agent's key wrote %d hold postings, want 0", holds)
	}

	// A second pass moves nothing; the list shows it paused and ended.
	if again, err := store.EndAgentsDue(ctx, endsAt.Add(time.Minute)); err != nil || len(again) != 0 {
		t.Fatalf("a second pass ended %v, %v; want none", again, err)
	}
	if got := withdraws(); len(got) != 2 {
		t.Fatalf("a second pass wrote withdraws: %v", got)
	}
	_, book := call(http.MethodGet, base, ``)
	got := book["agents"].([]any)[0].(map[string]any)
	if got["paused_at"] == nil || got["ended_at"] == nil || !isAt(got["ends_at"], endsAt) || got["balance_ulxc"].(float64) != 0 {
		t.Fatalf("listed as %v, want paused, ended and empty", got)
	}
}

// B28.311 — the date itself refuses the agent, before any sweep has run: an agent whose end date has passed holds
// nothing, whatever its balance.
func TestAgentEndDate_PassedRefusesBeforeTheSweep(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-end-date-unswept"
	if _, err := pool.Exec(ctx, `INSERT INTO lxc_balances (workspace_id, balance, cash_backed_ulxc) VALUES ($1, 5000000, 5000000)`, ws); err != nil {
		t.Fatal(err)
	}
	store := economy.NewDualTokenStore(nil, pool, nil)
	a, err := store.CreateAgent(ctx, ws, "temp", "owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, ws, a.ID, "key-temp"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FundAgent(ctx, ws, a.ID, 2_000_000); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_accounts SET ends_at = now() - interval '1 second' WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	err = store.ReserveLXCForAgent(ctx, "key-temp", ws, "res-late", 100_000, economy.AgentDebitMeta{})
	if !errors.Is(err, economy.ErrAgentRule) || !strings.Contains(err.Error(), "end date") {
		t.Fatalf("a hold past the end date = %v, want refused for its end date", err)
	}
}
