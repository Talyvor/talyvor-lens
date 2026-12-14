package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
)

// admin_lxc_grant_handler_test.go — the ADMIN-ONLY comped-LXC grant (POST /v1/admin/lxc/grant).
//
// A fresh workspace has 0 LXC and (without Stripe) no funding path, so it cannot transact. This
// endpoint funds it through economy.GrantLXC — the SAME atomic ledger+balance move as a purchase —
// recorded under LXCTypeGrant so a comp is never mistaken for paid revenue. requireAdmin at the route;
// default-off behind LENS_ADMIN_LXC_GRANT_ENABLED (off ⇒ route absent).

// lxcGrantStore returns a DualTokenStore over the test's own clone of the migrated database (agentRoutesDB).
// nil ledger + nil rate engine: GrantLXC only uses the pool.
func lxcGrantStore(t *testing.T) (*economy.DualTokenStore, *pgxpool.Pool) {
	t.Helper()
	pool := agentRoutesDB(t)
	return economy.NewDualTokenStore(nil, pool, nil), pool
}

// lxcState reads a workspace's µLXC balance and its grant-ledger rows (count + summed amount).
func lxcState(t *testing.T, pool *pgxpool.Pool, ws string) (balance int64, grantRows int, grantSum int64) {
	t.Helper()
	ctx := context.Background()
	if err := pool.QueryRow(ctx, `SELECT COALESCE(balance,0) FROM lxc_balances WHERE workspace_id=$1`, ws).Scan(&balance); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("read lxc balance: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*), COALESCE(SUM(amount),0) FROM lxc_ledger WHERE workspace_id=$1 AND type='admin_grant'`, ws).
		Scan(&grantRows, &grantSum); err != nil {
		t.Fatalf("read grant ledger: %v", err)
	}
	return
}

func serveGrant(h http.Handler, body string) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	r.Method(http.MethodPost, "/v1/admin/lxc/grant", h)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/admin/lxc/grant", strings.NewReader(body)))
	return w
}

var (
	adminAuthn    = fakeAuthn{ctx: &auth.AuthContext{IsAdmin: true}}
	nonAdminAuthn = fakeAuthn{ctx: &auth.AuthContext{WorkspaceID: "ws-attacker", IsAdmin: false}}
)

// TestAdminLXCGrant_AdminGrant_BalanceAndLedgerConsistent proves the money invariant: an admin grant
// of N µLXC moves the balance to exactly N (from 0) AND writes exactly ONE lxc_ledger row of type
// 'admin_grant' for N — atomically, integer µLXC, and self-describing (never 'purchase').
func TestAdminLXCGrant_AdminGrant_BalanceAndLedgerConsistent(t *testing.T) {
	t.Parallel()
	store, pool := lxcGrantStore(t)
	const ws = "ws-grant-happy"
	const amt int64 = 250_000 // µLXC

	w := serveGrant(requireAdmin(adminAuthn, newAdminLXCGrantHandler(store)),
		`{"workspace_id":"`+ws+`","amount_ulxc":250000,"reason":"trial onboarding"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("admin grant: status=%d body=%s, want 200", w.Code, w.Body.String())
	}
	bal, rows, sum := lxcState(t, pool, ws)
	if bal != amt {
		t.Fatalf("balance=%d µLXC, want exactly the grant %d", bal, amt)
	}
	if rows != 1 || sum != amt {
		t.Fatalf("grant ledger: rows=%d sum=%d µLXC, want exactly 1 row summing to %d", rows, sum, amt)
	}
	// The row must be self-describing as a comp — never counted as paid revenue.
	var purchases int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM lxc_ledger WHERE workspace_id=$1 AND type='purchase'`, ws).Scan(&purchases); err != nil {
		t.Fatal(err)
	}
	if purchases != 0 {
		t.Fatalf("a comped grant must NOT be recorded as a purchase; found %d purchase rows", purchases)
	}
}

// TestAdminLXCGrant_NonAdminRefused: requireAdmin refuses a non-admin caller (401) BEFORE the handler
// runs — no ledger row, balance untouched.
func TestAdminLXCGrant_NonAdminRefused(t *testing.T) {
	t.Parallel()
	store, pool := lxcGrantStore(t)
	const ws = "ws-grant-nonadmin"

	w := serveGrant(requireAdmin(nonAdminAuthn, newAdminLXCGrantHandler(store)),
		`{"workspace_id":"`+ws+`","amount_ulxc":100000}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("non-admin grant: status=%d, want 401", w.Code)
	}
	if bal, rows, _ := lxcState(t, pool, ws); bal != 0 || rows != 0 {
		t.Fatalf("non-admin refusal must leave state untouched; got balance=%d rows=%d", bal, rows)
	}
}

// TestAdminLXCGrant_CrossTenant_NonAdminCannotGrantAnotherWorkspace: a non-admin key (ws-attacker)
// cannot mint LXC into ANOTHER workspace — requireAdmin 401s it and the target stays at zero.
func TestAdminLXCGrant_CrossTenant_NonAdminCannotGrantAnotherWorkspace(t *testing.T) {
	t.Parallel()
	store, pool := lxcGrantStore(t)
	const target = "ws-grant-victim"

	w := serveGrant(requireAdmin(nonAdminAuthn, newAdminLXCGrantHandler(store)),
		`{"workspace_id":"`+target+`","amount_ulxc":999999}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("cross-tenant non-admin grant: status=%d, want 401", w.Code)
	}
	if bal, rows, _ := lxcState(t, pool, target); bal != 0 || rows != 0 {
		t.Fatalf("cross-tenant grant must NOT credit the target; got balance=%d rows=%d", bal, rows)
	}
}

// TestAdminLXCGrant_PositiveAmountValidation: an admin cannot grant a non-positive amount — 400, no row.
func TestAdminLXCGrant_PositiveAmountValidation(t *testing.T) {
	t.Parallel()
	store, pool := lxcGrantStore(t)
	const ws = "ws-grant-nonpos"
	for _, body := range []string{
		`{"workspace_id":"` + ws + `","amount_ulxc":0}`,
		`{"workspace_id":"` + ws + `","amount_ulxc":-5}`,
	} {
		w := serveGrant(requireAdmin(adminAuthn, newAdminLXCGrantHandler(store)), body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("non-positive grant %q: status=%d, want 400", body, w.Code)
		}
	}
	if bal, rows, _ := lxcState(t, pool, ws); bal != 0 || rows != 0 {
		t.Fatalf("rejected grant must write nothing; got balance=%d rows=%d", bal, rows)
	}
}

// TestAdminLXCGrantRoute_FlagGated pins that main.go registers POST /v1/admin/lxc/grant ONLY inside
// `if cfg.AdminLXCGrantEnabled` and behind requireAdmin — so flag-off ⇒ the route is not registered
// (chi 404). RED until the route is wired; mutation-teeth: drop the flag guard and this fails.
func TestAdminLXCGrantRoute_FlagGated(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	regs, _, _, err := scanRouteRegistrations("main.go", src)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	if len(regs) < 100 {
		t.Fatalf("only %d route registrations parsed from main.go — the scan is blind", len(regs))
	}
	found := false
	for _, r := range regs {
		if r.path != "/v1/admin/lxc/grant" || r.verb != "Post" {
			continue
		}
		found = true
		if !r.gatedOn("cfg.AdminLXCGrantEnabled") {
			t.Fatalf("POST /v1/admin/lxc/grant is registered at main.go line %d with enclosing "+
				"conditions %v — it must be INSIDE `if cfg.AdminLXCGrantEnabled {` so the route is "+
				"absent when the flag is off. This route MINTS LXC.", r.line, r.conds)
		}
		if !r.wrapsCall("requireAdmin") || !r.wrapsCall("newAdminLXCGrantHandler") {
			t.Fatalf("POST /v1/admin/lxc/grant is registered with handler %s — it must be wrapped in "+
				"requireAdmin(authManager, newAdminLXCGrantHandler(...))", r.handler)
		}
	}
	if !found {
		t.Fatal("POST /v1/admin/lxc/grant is not registered in main.go at all — this guard has gone blind; re-anchor it")
	}
}
