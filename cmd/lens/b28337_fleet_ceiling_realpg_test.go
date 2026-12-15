package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/tenant"
)

// B28.337 — through the routes B28.65's screen calls, on a migrated schema: the owner sets a ceiling on what all the
// agents together spend this month. A hold that would pass it writes nothing and pauses every agent, so the next hold
// on any agent writes nothing; resumed, the hold that reaches the ceiling exactly goes through and pauses them all again.
func TestB28337_PastTheFleetCeilingTheNextHoldOnAnyAgentWritesNothing(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-fleet-ceiling"
	if _, err := pool.Exec(ctx, `INSERT INTO lxc_balances (workspace_id, balance, cash_backed_ulxc) VALUES ($1, 20000000, 20000000)`, ws); err != nil {
		t.Fatal(err)
	}
	store := economy.NewDualTokenStore(nil, pool, nil)
	r := chi.NewRouter()
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	proxyKey := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "k", Scopes: []string{auth.ScopeProxy}}
	call := func(who *auth.AuthContext, method, path, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	base := "/v1/workspaces/" + ws + "/agents"
	var agents, keys []string
	for _, name := range []string{"researcher", "buyer"} {
		_, a := call(owner, http.MethodPost, base, `{"name":"`+name+`"}`)
		agent := a["id"].(string)
		_, k := call(owner, http.MethodPost, base+"/"+agent+"/keys", `{"name":"`+name+` key"}`)
		if code, out := call(owner, http.MethodPost, base+"/"+agent+"/fund", `{"amount_ulxc":5000000}`); code != http.StatusOK {
			t.Fatalf("fund = %d %v", code, out)
		}
		agents, keys = append(agents, agent), append(keys, k["id"].(string))
	}
	holds := func(agent string) (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_postings WHERE workspace_id = $1 AND account = $2 AND kind = 'hold'`,
			ws, "agent:"+agent).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	hold := func(i int, ref string, amount int64) error {
		return store.ReserveLXCForAgent(ctx, keys[i], ws, ref, amount, economy.AgentDebitMeta{})
	}
	ceiling := func() map[string]any {
		t.Helper()
		code, out := call(owner, http.MethodGet, base+"/fleet-ceiling", "")
		if code != http.StatusOK {
			t.Fatalf("GET fleet-ceiling = %d %v", code, out)
		}
		return out
	}

	if out := ceiling(); out["monthly_ceiling_ulxc"].(float64) != 0 || out["reached"] != false {
		t.Fatalf("no ceiling set reads %v, want 0 and not reached", out)
	}
	if code, _ := call(proxyKey, http.MethodPut, base+"/fleet-ceiling", `{"monthly_ceiling_ulxc":3000000}`); code != http.StatusForbidden {
		t.Fatalf("a proxy key set the ceiling: %d, want 403", code)
	}
	if code, out := call(owner, http.MethodPut, base+"/fleet-ceiling", `{"monthly_ceiling_ulxc":3000000}`); code != http.StatusOK ||
		out["monthly_ceiling_ulxc"].(float64) != 3_000_000 {
		t.Fatalf("set the ceiling = %d %v", code, out)
	}

	// 2 of the 3 LXC: under the ceiling, held.
	if err := hold(0, "res-a-1", 2_000_000); err != nil || holds(agents[0]) != 1 {
		t.Fatalf("a hold under the ceiling: %v, %d holds; want held", err, holds(agents[0]))
	}
	// Another agent's 2 would take them all past it: refused, nothing written, every agent paused.
	if err := hold(1, "res-b-1", 2_000_000); !errors.Is(err, economy.ErrAgentRule) || !strings.Contains(err.Error(), "ceiling") {
		t.Fatalf("a hold past the ceiling = %v, want refused naming the ceiling", err)
	}
	if n := holds(agents[1]); n != 0 {
		t.Fatalf("a hold past the ceiling wrote %d hold postings, want none", n)
	}
	if out := ceiling(); out["all_paused"] != true || !strings.Contains(out["all_paused_reason"].(string), "ceiling") ||
		out["spent_ulxc"].(float64) != 2_000_000 {
		t.Fatalf("after the ceiling was passed it reads %v, want every agent paused by the ceiling, 2 LXC spent", out)
	}
	// The next hold on any agent writes nothing, even one that would fit.
	if err := hold(1, "res-b-2", 500_000); !errors.Is(err, economy.ErrAgentRule) || holds(agents[1]) != 0 {
		t.Fatalf("the next hold on the other agent: %v, %d holds; want refused, none", err, holds(agents[1]))
	}
	if err := hold(0, "res-a-2", 1); !errors.Is(err, economy.ErrAgentRule) || holds(agents[0]) != 1 {
		t.Fatalf("the next hold on the first agent: %v, %d holds; want refused, still 1", err, holds(agents[0]))
	}

	// Resumed, the hold that reaches the ceiling exactly is written, and pauses them all again.
	if code, out := call(owner, http.MethodPost, base+"/resume-all", ``); code != http.StatusOK {
		t.Fatalf("resume-all = %d %v", code, out)
	}
	if err := hold(1, "res-b-3", 1_000_000); err != nil || holds(agents[1]) != 1 {
		t.Fatalf("the hold that reaches the ceiling: %v, %d holds; want held", err, holds(agents[1]))
	}
	if out := ceiling(); out["reached"] != true || out["all_paused"] != true {
		t.Fatalf("at the ceiling it reads %v, want reached and every agent paused", out)
	}
	if err := hold(0, "res-a-3", 1); !errors.Is(err, economy.ErrAgentRule) || holds(agents[0]) != 1 {
		t.Fatalf("a hold after the ceiling was reached: %v, %d holds; want refused, still 1", err, holds(agents[0]))
	}

	// Raising it, in a workspace with no passkey, is instant; clearing it lets the agents spend again once resumed.
	if code, out := call(owner, http.MethodPost, base+"/fleet-ceiling/challenge", `{"monthly_ceiling_ulxc":0}`); code != http.StatusOK ||
		out["looser"] != true {
		t.Fatalf("clearing the ceiling's challenge = %d %v, want looser", code, out)
	}
	if code, out := call(owner, http.MethodPut, base+"/fleet-ceiling", `{"monthly_ceiling_ulxc":0}`); code != http.StatusOK ||
		out["monthly_ceiling_ulxc"].(float64) != 0 {
		t.Fatalf("clear the ceiling = %d %v", code, out)
	}
	if code, out := call(owner, http.MethodPost, base+"/resume-all", ``); code != http.StatusOK {
		t.Fatalf("resume-all = %d %v", code, out)
	}
	if err := hold(0, "res-a-4", 1_000_000); err != nil || holds(agents[0]) != 2 {
		t.Fatalf("a hold with no ceiling: %v, %d holds; want held", err, holds(agents[0]))
	}
}
