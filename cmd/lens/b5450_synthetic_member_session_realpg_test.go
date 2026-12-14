package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/members"
	"github.com/talyvor/lens/internal/tenant"
	"github.com/talyvor/lens/internal/workspace"
)

// B54.50 — the testers get a member's token for a test workspace on the synthetic key, never the provisioning secret:
// a live invite to that test workspace gives a read-only token for at most an hour; an invite to another workspace, a
// revoked or used-up one, a real workspace and a wrong key mint nothing and add no member.
func TestSyntheticMemberSession_AnInviteToATestWorkspaceGivesAReadOnlyTokenAndNothingElseMintsOne(t *testing.T) {
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const testWS, otherWS, realWS = "s-b5450-members", "s-b5450-other", "ws-b5450-real"
	const syntheticKey = "b5450-synthetic-key"
	wsm := workspace.New(pool)
	for _, ws := range []string{testWS, otherWS} {
		if err := wsm.CreateSynthetic(ctx, ws, "Test members", "business"); err != nil {
			t.Fatal(err)
		}
	}
	if err := wsm.RegisterWorkspace(ctx, workspace.Workspace{ID: realWS, Name: "Real Ltd"}); err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	store := members.New(pool)
	am := auth.NewManager("", key, auth.New(pool), tenant.NewStore(pool)).WithMemberCheck(store.LiveMember)
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(auth.AuthMiddleware(auth.New(pool), am))
		authed.Use(workspaceIsolationMiddleware)
		// A read a member may make (B54.15) and a write, with no gate of their own.
		probe := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
		authed.Get("/v1/workspaces/{wsID}/agents", probe)
		authed.Post("/v1/workspaces/{wsID}/agents", probe)
	})
	mountSyntheticRoutes(r, syntheticKey, syntheticDeps{workspaces: wsm, audit: pool, plans: pool, members: store,
		mint: func(workspaceID, userID string, scopes []string, ttl time.Duration) (string, error) {
			return auth.GenerateToken(workspaceID, userID, scopes, key, ttl)
		}})

	call := func(token, method, path, body string, hdr ...string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	memberSession := func(ws, identity, invite, synthetic string) (int, map[string]any) {
		t.Helper()
		return call("", http.MethodPost, "/v1/synthetic/workspaces/"+ws+"/member-session",
			`{"identity":"`+identity+`","token":"`+invite+`","ttl_hours":100000}`, syntheticKeyHeader, synthetic)
	}
	invite := func(ws string, uses int) members.Invite {
		t.Helper()
		exp := time.Now().Add(time.Hour)
		inv, err := store.CreateInvite(ctx, ws, uses, &exp)
		if err != nil {
			t.Fatal(err)
		}
		return inv
	}
	memberRows := func(ws string) (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM workspace_members WHERE workspace_id = $1`, ws).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// A live invite to the test workspace: a token that reads it, writes nothing, and lasts at most an hour.
	live := invite(testWS, 1)
	code, out := memberSession(testWS, "nightly-member", live.Token, syntheticKey)
	tok, _ := out["token"].(string)
	if code != http.StatusOK || tok == "" || out["workspace_id"] != testWS {
		t.Fatalf("a live invite's member session = %d %v, want 200 with a token", code, out)
	}
	if exp, err := time.Parse(time.RFC3339, out["expires_at"].(string)); err != nil || time.Until(exp) > time.Hour+time.Minute {
		t.Fatalf("expires_at = %v (%v), want at most an hour", out["expires_at"], err)
	}
	if code, _ := call(tok, http.MethodGet, "/v1/workspaces/"+testWS+"/agents", ``); code != http.StatusOK {
		t.Fatalf("the member reads the test workspace = %d, want 200", code)
	}
	if code, _ := call(tok, http.MethodPost, "/v1/workspaces/"+testWS+"/agents", `{}`); code != http.StatusForbidden {
		t.Fatalf("the member writes = %d, want 403", code)
	}
	if code, _ := call(tok, http.MethodGet, "/v1/workspaces/"+otherWS+"/agents", ``); code != http.StatusForbidden {
		t.Fatalf("the member reads another workspace = %d, want 403", code)
	}
	if n := memberRows(testWS); n != 1 {
		t.Fatalf("the test workspace has %d members, want 1", n)
	}

	// Refused, minting nothing and adding no one: the used-up invite again, a revoked one, an invite to another test
	// workspace, a real workspace's invite on its own id, and a wrong or missing key.
	if code, out := memberSession(testWS, "second-member", live.Token, syntheticKey); code != http.StatusNotFound || out["token"] != nil {
		t.Fatalf("a used-up invite = %d %v, want 404 and no token", code, out)
	}
	revoked := invite(testWS, 5)
	if _, err := store.RevokeInvite(ctx, testWS, revoked.ID); err != nil {
		t.Fatal(err)
	}
	if code, out := memberSession(testWS, "second-member", revoked.Token, syntheticKey); code != http.StatusNotFound || out["token"] != nil {
		t.Fatalf("a revoked invite = %d %v, want 404 and no token", code, out)
	}
	other := invite(otherWS, 5)
	if code, out := memberSession(testWS, "second-member", other.Token, syntheticKey); code != http.StatusNotFound || out["token"] != nil {
		t.Fatalf("another workspace's invite = %d %v, want 404 and no token", code, out)
	}
	real := invite(realWS, 5)
	if code, out := memberSession(realWS, "second-member", real.Token, syntheticKey); code != http.StatusNotFound || out["token"] != nil {
		t.Fatalf("a real workspace's invite = %d %v, want 404 and no token", code, out)
	}
	for _, k := range []string{"wrong-key", ""} {
		if code, out := memberSession(testWS, "second-member", invite(testWS, 5).Token, k); code != http.StatusUnauthorized || out["token"] != nil {
			t.Fatalf("synthetic key %q = %d %v, want 401 and no token", k, code, out)
		}
	}
	if a, b, c := memberRows(testWS), memberRows(otherWS), memberRows(realWS); a != 1 || b != 0 || c != 0 {
		t.Fatalf("members after the refusals: test %d, other %d, real %d; want 1, 0, 0", a, b, c)
	}
}
