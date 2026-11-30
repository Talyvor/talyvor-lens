package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/tenant"
	"github.com/talyvor/lens/internal/workspace"
)

// B62.13, red first — the testers bring an approved, unused approval to the end of its 24 hours on a test workspace,
// so the nightly sees B28.39's lapsed half: the agent's retry after it is held 202 for a fresh approval with no
// posting, the list shows the old one expired and approving it again is 404. Without the key, on a real workspace, of
// another workspace's approval or of a pending one it is refused and the approval is unchanged. On main the route is
// not there.
func TestB6213_TheTestersEndAnApprovedApprovalAndTheRetryWritesNoPosting(t *testing.T) {
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, realWS = "s-b6213-expire", "ws-b6213-real"
	const syntheticKey = "b6213-synthetic-key"
	store, ag := b501Agents(t, pool, ws)
	if _, err := pool.Exec(ctx, `UPDATE workspaces SET synthetic = true WHERE id = $1`, ws); err != nil {
		t.Fatal(err)
	}
	_, realAg := b501Agents(t, pool, realWS)
	for _, a := range []struct{ ws, id, key string }{{ws, ag[0].ID, "key-b6213"}, {realWS, realAg[0].ID, "key-b6213-real"}} {
		if _, err := store.SetAgentRules(ctx, a.ws, a.id, economy.AgentRules{ApprovalAboveULXC: 1_000_000}); err != nil {
			t.Fatal(err)
		}
		if err := store.AttachAgentKey(ctx, a.ws, a.id, a.key); err != nil {
			t.Fatal(err)
		}
	}
	r := chi.NewRouter()
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	mountSyntheticRoutes(r, syntheticKey, syntheticDeps{workspaces: workspace.New(pool), audit: pool, due: syntheticDueDeps{db: pool, approvals: store}})
	call := func(who *auth.AuthContext, method, path, body string, hdr ...string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		if who != nil {
			req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	owner := func(in string) *auth.AuthContext {
		return &auth.AuthContext{WorkspaceID: in, AuthMethod: auth.MethodJWT, UserID: "user-owner", Scopes: []string{auth.ScopeKeys}}
	}
	pay := func(in string, from, to economy.Agent, key, memo string) (int, string) {
		return call(&auth.AuthContext{WorkspaceID: in, APIKeyID: key}, http.MethodPost, "/v1/workspaces/"+in+"/agents/"+from.ID+"/pay",
			`{"to_agent_id": "`+to.ID+`", "amount_ulxc": 5000000, "memo": "`+memo+`"}`)
	}
	approve := func(in, id string) (int, string) {
		return call(owner(in), http.MethodPost, "/v1/workspaces/"+in+"/agents/approvals/"+id+"/approve", `{}`)
	}
	expire := func(in, id, key string) (int, string) {
		return call(nil, http.MethodPost, "/v1/synthetic/workspaces/"+in+"/agents/approvals/"+id+"/expire", `{}`, syntheticKeyHeader, key)
	}
	ends := func(id string) time.Time {
		t.Helper()
		var at time.Time
		if err := pool.QueryRow(ctx, `SELECT expires_at FROM agent_approvals WHERE id = $1`, id).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	listed := func(id string) economy.AgentApproval {
		t.Helper()
		code, body := call(owner(ws), http.MethodGet, "/v1/workspaces/"+ws+"/agents/approvals", "")
		var out struct {
			Approvals []economy.AgentApproval `json:"approvals"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil {
			t.Fatalf("the approvals list: %d %s", code, body)
		}
		for _, a := range out.Approvals {
			if a.ID == id {
				return a
			}
		}
		t.Fatalf("approval %s is not in the list %s", id, body)
		return economy.AgentApproval{}
	}

	if code, body := pay(ws, ag[0], ag[1], "key-b6213", "lapse"); code != http.StatusAccepted {
		t.Fatalf("the first payment: %d %s, want 202 waiting for approval", code, body)
	}
	late := b5018Pending(t, pool, ag[0].ID, "lapse")
	if code, body := expire(ws, late, syntheticKey); code != http.StatusConflict {
		t.Fatalf("expire a pending approval: %d %s, want 409", code, body)
	}
	if code, body := approve(ws, late); code != http.StatusOK {
		t.Fatalf("approve: %d %s", code, body)
	}
	if code, body := pay(realWS, realAg[0], realAg[1], "key-b6213-real", "real"); code != http.StatusAccepted {
		t.Fatalf("the real workspace's payment: %d %s, want 202", code, body)
	}
	real := b5018Pending(t, pool, realAg[0].ID, "real")
	if code, body := approve(realWS, real); code != http.StatusOK {
		t.Fatalf("approve on the real workspace: %d %s", code, body)
	}
	lateEnds, realEnds := ends(late), ends(real)
	for _, c := range []struct {
		name, in, id, key string
		want              int
	}{
		{"without the synthetic key", ws, late, "", http.StatusUnauthorized},
		{"with a wrong key", ws, late, "wrong", http.StatusUnauthorized},
		{"on a real workspace", realWS, real, syntheticKey, http.StatusNotFound},
		{"of another workspace's approval", ws, real, syntheticKey, http.StatusNotFound},
		{"of an approval that is not there", ws, "apr_missing", syntheticKey, http.StatusNotFound},
	} {
		if code, body := expire(c.in, c.id, c.key); code != c.want {
			t.Fatalf("expire %s: %d %s, want %d", c.name, code, body, c.want)
		}
		if !ends(late).Equal(lateEnds) || !ends(real).Equal(realEnds) {
			t.Fatalf("expire %s changed an approval's end", c.name)
		}
	}

	code, body := expire(ws, late, syntheticKey)
	var out struct {
		ApprovalID string    `json:"approval_id"`
		ExpiresAt  time.Time `json:"expires_at"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil || out.ApprovalID != late || out.ExpiresAt.After(time.Now()) ||
		!out.ExpiresAt.Equal(ends(late)) {
		t.Fatalf("expire the approved approval: %d %s, want 200 naming it and ending now", code, body)
	}
	if code, body := expire(ws, late, syntheticKey); code != http.StatusConflict {
		t.Fatalf("expire it again: %d %s, want 409", code, body)
	}

	// The agent's retry: held for a fresh approval because the approval expired, and nothing paid.
	code, body = pay(ws, ag[0], ag[1], "key-b6213", "lapse")
	if code != http.StatusAccepted || !strings.Contains(body, `"status":"pending_approval"`) || !strings.Contains(body, "the approval expired, ask again") {
		t.Fatalf("the retry after expiry: %d %s, want 202 waiting for a fresh approval because the approval expired", code, body)
	}
	if fresh := b5018Pending(t, pool, ag[0].ID, "lapse"); fresh == late {
		t.Fatal("the retry found the expired approval, not a fresh one")
	}
	if n, sum := b501Postings(t, pool, "agent:"+ag[1].ID); n != 0 || sum != 0 {
		t.Fatalf("the payee's postings after the expired retry = %d summing %d, want none", n, sum)
	}
	if l := listed(late); l.Status != "expired" {
		t.Errorf("the list shows the expired approval %s, want expired", l.Status)
	}
	if code, body := approve(ws, late); code != http.StatusNotFound {
		t.Errorf("approving the expired approval again: %d %s, want 404", code, body)
	}
	if ends(real) != realEnds {
		t.Error("the real workspace's approval's end moved")
	}
	b501ZeroSum(t, pool)
}
