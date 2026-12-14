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
)

// B28.314 — the routes the app's approval expiry (B28.39) uses: the owner approves an agent's payment, the approval
// lasts 24 hours from the tap, the approvals list shows when it ends and then shows it expired, and the agent's retry
// after that is held for a fresh approval with no posting; a retry inside the 24 hours pays once.
func TestB28314_ARetryAfterTheApprovalExpiresWritesNoPosting(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b28314"
	store, ag := b501Agents(t, pool, ws)
	if _, err := store.SetAgentRules(ctx, ws, ag[0].ID, economy.AgentRules{ApprovalAboveULXC: 1_000_000}); err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, ws, ag[0].ID, "key-b28314"); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-owner", Scopes: []string{auth.ScopeKeys}}
	agent := &auth.AuthContext{WorkspaceID: ws, APIKeyID: "key-b28314"}
	call := func(who *auth.AuthContext, method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, "/v1/workspaces/"+ws+"/agents/"+path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	pay := func(memo string) (int, string) {
		return call(agent, http.MethodPost, ag[0].ID+"/pay", `{"to_agent_id": "`+ag[1].ID+`", "amount_ulxc": 5000000, "memo": "`+memo+`"}`)
	}
	approve := func(id string) economy.AgentApproval {
		t.Helper()
		code, body := call(owner, http.MethodPost, "approvals/"+id+"/approve", `{}`)
		var a economy.AgentApproval
		if code != http.StatusOK || json.Unmarshal([]byte(body), &a) != nil {
			t.Fatalf("approve %s: %d %s", id, code, body)
		}
		return a
	}
	listed := func(id string) economy.AgentApproval {
		t.Helper()
		code, body := call(owner, http.MethodGet, "approvals", "")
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

	// Approved, then left unused past its 24 hours: the list says expired, and the retry is held again with no posting.
	if code, body := pay("late"); code != http.StatusAccepted {
		t.Fatalf("the first payment: %d %s, want 202 waiting for approval", code, body)
	}
	late := b5018Pending(t, pool, ag[0].ID, "late")
	a := approve(late)
	if a.Status != "approved" || a.ExpiresAt == nil || a.DecidedAt == nil || a.ExpiresAt.Sub(*a.DecidedAt) != 24*time.Hour {
		t.Fatalf("the approved approval = %s decided %v expires %v, want approved and lasting 24 hours from the tap", a.Status, a.DecidedAt, a.ExpiresAt)
	}
	if l := listed(late); l.Status != "approved" || l.ExpiresAt == nil || !l.ExpiresAt.Equal(*a.ExpiresAt) {
		t.Errorf("the list shows %s ending %v, want approved ending %v", l.Status, l.ExpiresAt, a.ExpiresAt)
	}
	b5018Age(t, pool, late, 24*time.Hour+time.Minute)
	code, body := pay("late")
	if code != http.StatusAccepted || !strings.Contains(body, `"status":"pending_approval"`) || !strings.Contains(body, "the approval expired, ask again") {
		t.Errorf("the retry at 24h01: %d %s, want 202 waiting for a fresh approval because the approval expired", code, body)
	}
	if l := listed(late); l.Status != "expired" || l.ExpiresAt == nil || l.ExpiresAt.After(time.Now()) {
		t.Errorf("the list shows the expired approval %s ending %v, want expired with its end in the past", l.Status, l.ExpiresAt)
	}
	if n, sum := b501Postings(t, pool, "agent:"+ag[1].ID); n != 0 || sum != 0 {
		t.Fatalf("the payee's postings after the expired retry = %d summing %d, want none", n, sum)
	}
	if code, body := call(owner, http.MethodPost, "approvals/"+late+"/approve", `{}`); code != http.StatusNotFound {
		t.Errorf("approving the expired approval again: %d %s, want 404", code, body)
	}

	// The fresh request the retry filed, approved and used inside its 24 hours, pays exactly once.
	fresh := b5018Pending(t, pool, ag[0].ID, "late")
	if fresh == late {
		t.Fatal("the retry found the expired approval, not a fresh one")
	}
	approve(fresh)
	b5018Age(t, pool, fresh, 23*time.Hour+59*time.Minute)
	if code, body := pay("late"); code != http.StatusOK {
		t.Fatalf("the retry at 23h59: %d %s, want 200 paid", code, body)
	}
	if n, sum := b501Postings(t, pool, "agent:"+ag[1].ID); n != 1 || sum != 5_000_000 {
		t.Errorf("the payee's postings = %d summing %d, want the one paid inside the approval's life", n, sum)
	}
	if l := listed(fresh); l.Status != "used" {
		t.Errorf("the used approval shows %s, want used", l.Status)
	}
	b501ZeroSum(t, pool)
}
