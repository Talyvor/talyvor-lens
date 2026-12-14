package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/workspace"
)

// register_workspace_handler_test.go — the POST /v1/workspaces cross-tenant IDOR.
//
// RegisterWorkspace is a blind upsert on a body-supplied `id` (ON CONFLICT (id) DO UPDATE rewriting
// spend_limit_usd / cache_poolable / logging_policy / allowlists). The route carried no {wsID}
// segment (so workspaceIsolationMiddleware skipped it) and no admin gate — so ANY authenticated
// non-admin key could overwrite ANOTHER tenant's config. Fix: wrap the route in requireAdmin (the
// ~30-route control-plane sibling pattern); provisioning is privileged. The manager upsert and the
// bootstrap seed are untouched, and no money/ledger path is involved.

const wsVictim = "ws-victim-idor"

// attackBody: a non-admin tries to zero the victim's spend cap, force cross-tenant cache pooling,
// and blind the victim's audit logging.
const attackBody = `{"id":"ws-victim-idor","name":"x","spend_limit_usd":0,"cache_poolable":true,"logging_policy":"none"}`

// wsRegisterManager returns a workspace manager over the test's own clone of the migrated database
// (agentRoutesDB), so the real `workspaces` row shape comes from the same migrations the server runs.
func wsRegisterManager(t *testing.T) (*workspace.Manager, *pgxpool.Pool) {
	t.Helper()
	pool := agentRoutesDB(t)
	return workspace.New(pool), pool
}

// seedVictim provisions ws_victim with a real spend cap, no pooling, full logging — the state a
// cross-tenant overwrite would trample.
func seedVictim(t *testing.T, reg *workspace.Manager, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `DELETE FROM workspaces WHERE id=$1`, wsVictim); err != nil {
		t.Fatalf("clean victim: %v", err)
	}
	if err := reg.RegisterWorkspace(context.Background(), workspace.Workspace{
		ID: wsVictim, Name: "victim", SpendLimitUSD: 100, LoggingPolicy: workspace.LoggingFull,
	}); err != nil {
		t.Fatalf("seed victim: %v", err)
	}
	// A new workspace now DEFAULTS to cache_poolable=true (the new-workspace default); the
	// victim here is an OPTED-OUT tenant, so establish that explicitly via the consent setter.
	// Its false baseline is the state a cross-tenant overwrite must not be able to trample.
	if err := reg.SetCachePoolable(context.Background(), wsVictim, false); err != nil {
		t.Fatalf("opt victim out of pooling: %v", err)
	}
	if s, c, l := victimConfig(t, pool); s != 100 || c != false || l != "full" {
		t.Fatalf("seed precondition: got %v/%v/%q, want 100/false/full", s, c, l)
	}
}

func victimConfig(t *testing.T, pool *pgxpool.Pool) (spend float64, cachePoolable bool, logging string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(),
		`SELECT spend_limit_usd, cache_poolable, logging_policy FROM workspaces WHERE id=$1`, wsVictim).Scan(&spend, &cachePoolable, &logging); err != nil {
		t.Fatalf("read victim row: %v", err)
	}
	return
}

func serveRegister(h http.Handler, body string) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	r.Method(http.MethodPost, "/v1/workspaces", h)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/workspaces", strings.NewReader(body)))
	return w
}

// TestWorkspaceRegister_Ungated_CrossTenantOverwriteLands documents the VULN: the bare handler (the
// route's behavior before the fix) lets a non-admin overwrite another workspace's config.
func TestWorkspaceRegister_Ungated_CrossTenantOverwriteLands(t *testing.T) {
	t.Parallel()
	reg, pool := wsRegisterManager(t)
	seedVictim(t, reg, pool)

	w := serveRegister(newRegisterWorkspaceHandler(reg), attackBody)
	if w.Code != http.StatusCreated {
		t.Fatalf("ungated overwrite: status=%d, want 201 (the unguarded route accepts it)", w.Code)
	}
	// The ungated cross-tenant write still LANDS on spend_limit and logging (the IDOR the admin
	// gate exists to stop). cache_poolable, however, is now PRESERVED across the re-registration:
	// a symmetric pooling consent is never flipped by an upsert (workspace.RegisterWorkspace keeps
	// an existing row's value, and the ON CONFLICT clause does not touch cache_poolable). So the
	// victim's opt-OUT survives even an ungated overwrite — the attack cannot force it poolable.
	if s, c, l := victimConfig(t, pool); s != 0 || c != false || l != "none" {
		t.Fatalf("victim config = %v/%v/%q, want 0/false/none — spend+logging OVERWRITTEN (the IDOR), cache_poolable PRESERVED (pooling consent is not flippable by re-registration)", s, c, l)
	}
}

// TestWorkspaceRegister_AdminGated_CrossTenantRefused proves the FIX: wrapped in requireAdmin, a
// non-admin overwrite is refused 401 and the victim's config is UNCHANGED; an admin can still provision.
func TestWorkspaceRegister_AdminGated_CrossTenantRefused(t *testing.T) {
	t.Parallel()
	reg, pool := wsRegisterManager(t)
	seedVictim(t, reg, pool)

	nonAdmin := fakeAuthn{ctx: &auth.AuthContext{WorkspaceID: "ws-attacker", IsAdmin: false}}
	admin := fakeAuthn{ctx: &auth.AuthContext{IsAdmin: true}}

	// NON-ADMIN → 401, victim config UNCHANGED.
	w := serveRegister(requireAdmin(nonAdmin, newRegisterWorkspaceHandler(reg)), attackBody)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("non-admin overwrite: status=%d, want 401 (admin credentials required)", w.Code)
	}
	if s, c, l := victimConfig(t, pool); s != 100 || c != false || l != "full" {
		t.Fatalf("CROSS-TENANT WRITE LANDED despite the gate: victim = %v/%v/%q, want UNCHANGED 100/false/full", s, c, l)
	}

	// ADMIN → 201: provisioning/registration still works for the operator.
	w = serveRegister(requireAdmin(admin, newRegisterWorkspaceHandler(reg)), `{"id":"ws-new-admin-idor","name":"n"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("admin register: status=%d, want 201 (provisioning must still work)", w.Code)
	}
}

// TestWorkspaceRegisterRoute_WiredWithRequireAdmin pins that main.go's POST /v1/workspaces route is
// actually wrapped in requireAdmin — RED until the fix lands; the mutation-teeth (remove the wrap)
// resurrects the cross-tenant overwrite and fails here.
func TestWorkspaceRegisterRoute_WiredWithRequireAdmin(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	regs, _, _, err := scanRouteRegistrations("main.go", src)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	// Vacuity floor: a scan that found no registrations would find no ungated one either.
	if len(regs) < 100 {
		t.Fatalf("only %d route registrations parsed from main.go — the scan is blind", len(regs))
	}
	found := false
	for _, r := range regs {
		if r.path != "/v1/workspaces" || r.verb != "Post" {
			continue
		}
		found = true
		if !r.wrapsCall("requireAdmin") {
			t.Fatalf("POST /v1/workspaces is registered at main.go line %d with handler %s — it must "+
				"be wrapped in requireAdmin(authManager, …); the cross-tenant IDOR gate is missing "+
				"(see TestWorkspaceRegister_Ungated_CrossTenantOverwriteLands for what lands without it)",
				r.line, r.handler)
		}
	}
	if !found {
		t.Fatal("POST /v1/workspaces is not registered in main.go at all — this guard has gone blind; re-anchor it")
	}
}
