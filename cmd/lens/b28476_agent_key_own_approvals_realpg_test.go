package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/a2acard"
	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/kya"
	"github.com/talyvor/lens/internal/tenant"
)

// B28.476 — an agent's own key reads only its own approvals, as it reads only its own entry on the book (B50.23): the
// list and its CSV carry its own agent's, and the one-approval read and its evidence are 404 for another agent's. An
// approver agent (B45.28) also reads the requests of the agent it approves for, which it is asked to approve. The owner
// reads every approval, and a key from another workspace reads none of this one's.
func TestB28476_AnAgentsKeyReadsOnlyItsOwnApprovals(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, other = "ws-b28476", "ws-b28476-other"
	store, ag := b501Agents(t, pool, ws)
	_, otherAg := b501Agents(t, pool, other)
	key, _, err := kya.ParseKey("")
	if err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	mountAgentApproverRoutes(r, store, a2acard.New(store, key.Derive, "https://lens.test"))
	// Agent A is the payer, B the payee, C the other; each has its own key, and so does an agent in another workspace.
	a, b, c := ag[0].ID, ag[1].ID, ag[2].ID
	for keyID, agentID := range map[string]string{"k-a": a, "k-b": b, "k-c": c, "k-other": otherAg[0].ID} {
		if _, err := pool.Exec(ctx, `INSERT INTO agent_account_keys (scoped_key_id, agent_id) VALUES ($1, $2)`, keyID, agentID); err != nil {
			t.Fatal(err)
		}
	}
	keyOf := func(id, workspace string) *auth.AuthContext {
		return &auth.AuthContext{WorkspaceID: workspace, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: id, Scopes: []string{auth.ScopeProxy}}
	}
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-owner", Scopes: []string{auth.ScopeKeys}}
	call := func(who *auth.AuthContext, path string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	approval := func(from, to, memo string) string {
		t.Helper()
		if _, err := store.SetAgentRules(ctx, ws, from, economy.AgentRules{ApprovalAboveULXC: 1_000_000}); err != nil {
			t.Fatal(err)
		}
		x, err := store.RequestPaymentApproval(ctx, ws, from, to, 5_000_000, memo, "hosting")
		if err != nil {
			t.Fatal(err)
		}
		return x.ID
	}
	ofA, ofC := approval(a, b, "agent a's invoice"), approval(c, b, "agent c's invoice")
	base := "/v1/workspaces/" + ws + "/agents/approvals"
	ids := func(who *auth.AuthContext) map[string]bool {
		t.Helper()
		code, body := call(who, base)
		var list struct{ Approvals []economy.AgentApproval }
		if err := json.Unmarshal([]byte(body), &list); code != http.StatusOK || err != nil {
			t.Fatalf("%s reads the list: %d %s", who.APIKeyID, code, body)
		}
		got := map[string]bool{}
		for _, x := range list.Approvals {
			got[x.ID] = true
		}
		return got
	}

	// Agent A's key: its own approval in the list and the CSV, and 404 on C's, read or evidence.
	if got := ids(keyOf("k-a", ws)); !got[ofA] || got[ofC] {
		t.Errorf("agent A's key lists %v; want only its own %s", got, ofA)
	}
	if code, body := call(keyOf("k-a", ws), base+"?format=csv"); code != http.StatusOK || !strings.Contains(body, ofA) ||
		strings.Contains(body, ofC) || strings.Contains(body, "agent c's invoice") {
		t.Errorf("agent A's key reads the CSV: %d %s; want only its own approval", code, body)
	}
	if code, body := call(keyOf("k-a", ws), base+"/"+ofA); code != http.StatusOK || !strings.Contains(body, "agent a's invoice") {
		t.Errorf("agent A's key reads its own approval: %d %s", code, body)
	}
	for _, path := range []string{base + "/" + ofC, base + "/" + ofC + "/evidence"} {
		if code, body := call(keyOf("k-a", ws), path); code != http.StatusNotFound || strings.Contains(body, "agent c's invoice") {
			t.Errorf("agent A's key reads %s: %d %s; want 404", path, code, body)
		}
	}

	// Agent B, the payee of both, is named on them but asked neither: it reads none.
	if got := ids(keyOf("k-b", ws)); len(got) != 0 {
		t.Errorf("agent B's key lists %v; want none", got)
	}

	// Agent B made C's approver: it now reads C's requests, which it is asked to approve, and still not A's.
	if _, err := pool.Exec(ctx, `INSERT INTO agent_approvers (id, workspace_id, agent_id, approver_agent_id, limit_ulxc, mandate, signed_by)
		VALUES ('mandate-b28476', $1, $2, $3, 10000000, 'sd-jwt', 'device-key')`, ws, c, b); err != nil {
		t.Fatal(err)
	}
	if got := ids(keyOf("k-b", ws)); !got[ofC] || got[ofA] {
		t.Errorf("C's approver lists %v; want C's %s and not A's", got, ofC)
	}
	if code, body := call(keyOf("k-b", ws), base+"/"+ofC); code != http.StatusOK {
		t.Errorf("C's approver reads C's approval: %d %s", code, body)
	}
	if code, _ := call(keyOf("k-b", ws), base+"/"+ofA); code != http.StatusNotFound {
		t.Errorf("C's approver reads A's approval: %d; want 404", code)
	}

	// The owner reads both, and the one approval of either.
	if got := ids(owner); !got[ofA] || !got[ofC] {
		t.Errorf("the owner lists %v; want both", got)
	}
	for _, id := range []string{ofA, ofC} {
		if code, body := call(owner, base+"/"+id); code != http.StatusOK {
			t.Errorf("the owner reads %s: %d %s", id, code, body)
		}
	}

	// An agent's key from another workspace, at its own workspace's routes, finds neither.
	otherBase := "/v1/workspaces/" + other + "/agents/approvals"
	if code, body := call(keyOf("k-other", other), otherBase); code != http.StatusOK || strings.Contains(body, ofA) || strings.Contains(body, ofC) {
		t.Errorf("another workspace's key lists: %d %s; want neither approval", code, body)
	}
	for _, id := range []string{ofA, ofC} {
		if code, _ := call(keyOf("k-other", other), otherBase+"/"+id); code != http.StatusNotFound {
			t.Errorf("another workspace's key reads %s: %d; want 404", id, code)
		}
	}
}
