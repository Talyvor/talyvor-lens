package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/api"
	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/tenant"
)

// B50.66 — Andrei's probe, through the routes the apps call on a migrated schema: a NUL character in an agent's name,
// a payee's name, a pause reason or a standing order's memo is refused 400 with one sentence and writes nothing
// (before, the agent's name reached Postgres, which cannot store it, and Lens answered 500). Names in accents, emoji
// and non-Latin scripts still save.
func TestB5066_NULInANameOrNoteIsRefused400AndWritesNothing(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b5066-nul"
	confirmedAccounts(t, pool, ws)
	store := economy.NewDualTokenStore(nil, pool, nil)
	r := chi.NewRouter()
	r.Use(api.RefuseNULMiddleware) // as main.go mounts it, before every route
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	mountMoneyPayeeRoutes(r, store)
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(auth.WithAuthContext(req.Context(), owner))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	count := func(q string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, q, ws).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	refused := func(what string, code int, out map[string]any) {
		t.Helper()
		if code != http.StatusBadRequest || out["error"] != api.NULInputRefusal {
			t.Fatalf("%s holding a NUL = %d %v, want 400 %q", what, code, out, api.NULInputRefusal)
		}
	}
	agents := "/v1/workspaces/" + ws + "/agents"

	code, out := call(http.MethodPost, agents, `{"name":"Research\u0000"}`)
	refused("an agent's name", code, out)
	if n := count(`SELECT count(*) FROM agent_accounts WHERE workspace_id = $1`); n != 0 {
		t.Fatalf("%d agents written by a refused create, want 0", n)
	}
	code, out = call(http.MethodPost, "/v1/money/payees", `{"name":"Acme\u0000 Ltd","country":"GB","sort_code":"200000","account_number":"55779911"}`)
	refused("a payee's name", code, out)
	if n := count(`SELECT count(*) FROM money_payees WHERE workspace_id = $1`); n != 0 {
		t.Fatalf("%d payees written by a refused create, want 0", n)
	}

	// Ordinary names in any script still save (three: the plan this workspace is on allows three agents).
	ids := map[string]string{}
	for _, name := range []string{"Zoë's café", "研究助手 Рекламный агент", "Budget 🚀 bot"} {
		body, _ := json.Marshal(map[string]string{"name": name})
		code, out := call(http.MethodPost, agents, string(body))
		if code != http.StatusCreated {
			t.Fatalf("create %q = %d %v, want 201", name, code, out)
		}
		ids[name] = out["id"].(string)
	}
	var stored string
	if err := pool.QueryRow(ctx, `SELECT name FROM agent_accounts WHERE id = $1`, ids["研究助手 Рекламный агент"]).Scan(&stored); err != nil || stored != "研究助手 Рекламный агент" {
		t.Fatalf("stored name %q (%v), want 研究助手 Рекламный агент", stored, err)
	}

	id := ids["Zoë's café"]
	code, out = call(http.MethodPost, agents+"/"+id+"/pause", `{"reason":"over budget\u0000"}`)
	refused("a pause reason", code, out)
	if n := count(`SELECT count(*) FROM agent_accounts WHERE workspace_id = $1 AND paused_at IS NOT NULL`); n != 0 {
		t.Fatalf("%d agents paused by a refused pause, want 0", n)
	}
	// A backslash written as text before u0000 is not a NUL: that reason saves as written.
	if code, out := call(http.MethodPost, agents+"/"+id+"/pause", `{"reason":"see C:\\u0000 log"}`); code != http.StatusOK {
		t.Fatalf("pause with a written backslash = %d %v, want 200", code, out)
	}
	if err := pool.QueryRow(ctx, `SELECT paused_reason FROM agent_accounts WHERE id = $1`, id).Scan(&stored); err != nil || stored != `see C:\u0000 log` {
		t.Fatalf("stored reason %q (%v), want the backslash as written", stored, err)
	}
	code, out = call(http.MethodPost, agents+"/"+id+"/schedules",
		`{"to_agent_id":"`+ids["研究助手 Рекламный агент"]+`","amount_ulxc":1,"every":"day","memo":"rent\u0000"}`)
	refused("a standing order's memo", code, out)
	if n := count(`SELECT count(*) FROM agent_payment_schedules WHERE workspace_id = $1`); n != 0 {
		t.Fatalf("%d standing orders written by a refused create, want 0", n)
	}
}
