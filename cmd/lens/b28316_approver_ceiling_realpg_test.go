package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/tenant"
	"github.com/talyvor/lens/internal/workspace"
)

// B28.316 — an approver can approve only up to a ceiling, through the routes Team and roles and the approval sheet use.
// The owner gives an Approver a ceiling of $0.50 on PUT /roles, and GET /roles lists it; changing the role without
// naming a ceiling keeps it. Under the ceiling the Approver's approval pays, as before. Over it, the Approver's approval
// (one at a time or in a batch) is refused 403 over_approver_ceiling with the ceiling, the approval row stays pending and
// the retry writes no posting; the owner's approval then approves it and the retry writes exactly one.
func TestB28316_AnApprovalAboveTheApproversCeilingLeavesTheRowPending(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, email = "ws-b28316", "approver@b28316.example"
	if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix, account_type) VALUES ($1, $1, $1, 'business')`, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO lxc_balances (workspace_id, balance, cash_backed_ulxc) VALUES ($1, 40000000, 40000000)`, ws); err != nil {
		t.Fatal(err)
	}
	store := economy.NewDualTokenStore(nil, pool, nil)
	wsm := workspace.New(pool)
	r := chi.NewRouter()
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	mountWorkspaceRoleRoutes(r, wsm)
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	approver := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "approver-person", Role: workspace.RoleApprover}
	call := func(as *auth.AuthContext, method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), as))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	newAgent := func(name string) string {
		t.Helper()
		a, err := store.CreateAgent(ctx, ws, name, "user-owner")
		if err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	payer, supplier := newAgent("payer"), newAgent("supplier")
	if _, err := store.FundAgent(ctx, ws, payer, 40_000_000); err != nil {
		t.Fatal(err)
	}
	base := "/v1/workspaces/" + ws + "/agents/"
	// pay answers the status and how many pay entries have moved LXC from the payer to the supplier so far.
	pay := func(amount int64, memo string) (int, int) {
		t.Helper()
		code, body := call(owner, http.MethodPost, base+payer+"/pay", `{"to_agent_id":"`+supplier+`","amount_ulxc":`+strconv.FormatInt(amount, 10)+`,"memo":"`+memo+`"}`)
		if code != http.StatusOK && code != http.StatusAccepted {
			t.Fatalf("pay %s = %d %s", memo, code, body)
		}
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_postings p JOIN agent_postings q ON q.entry_id = p.entry_id
			WHERE p.workspace_id = $1 AND p.kind = 'pay' AND p.account = $2 AND p.amount_ulxc < 0
			  AND q.kind = 'pay' AND q.account = $3 AND q.amount_ulxc > 0`, ws, "agent:"+payer, "agent:"+supplier).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return code, n
	}
	// row reads the approval of memo as stored: its id and status.
	row := func(memo string) (string, string) {
		t.Helper()
		var id, status string
		if err := pool.QueryRow(ctx, `SELECT id, status FROM agent_approvals WHERE agent_id = $1 AND memo = $2`, payer, memo).Scan(&id, &status); err != nil {
			t.Fatalf("the approval of %s: %v", memo, err)
		}
		return id, status
	}

	// The owner gives the Approver a ceiling of $0.50; 1 LXC is $0.10.
	code, body := call(owner, http.MethodPut, "/v1/workspaces/"+ws+"/roles",
		`{"email":"`+email+`","role":"approver","approval_ceiling":{"amount_minor":50,"currency":"USD"}}`)
	if code != http.StatusOK || !strings.Contains(body, `"approval_ceiling_minor":50,"approval_ceiling_currency":"USD"`) {
		t.Fatalf("PUT roles with a ceiling = %d %s, want 200 with 50 USD", code, body)
	}
	if code, body := call(owner, http.MethodPut, "/v1/workspaces/"+ws+"/roles",
		`{"email":"`+email+`","role":"approver","approval_ceiling":{"amount_minor":50,"currency":"LXC"}}`); code != http.StatusBadRequest {
		t.Errorf("PUT roles with a ceiling in LXC = %d %s, want 400", code, body)
	}
	if code, body := call(owner, http.MethodPut, "/v1/workspaces/"+ws+"/roles", `{"email":"`+email+`","role":"approver"}`); code != http.StatusOK ||
		!strings.Contains(body, `"approval_ceiling_minor":50,"approval_ceiling_currency":"USD"`) {
		t.Fatalf("PUT roles naming no ceiling = %d %s, want the ceiling kept", code, body)
	}
	if code, body := call(owner, http.MethodGet, "/v1/workspaces/"+ws+"/roles", ""); code != http.StatusOK ||
		!strings.Contains(body, `"approval_ceiling_minor":50,"approval_ceiling_currency":"USD"`) {
		t.Fatalf("GET roles = %d %s, want the ceiling listed", code, body)
	}
	if _, err := wsm.TakeUpRole(ctx, ws, email, approver.UserID); err != nil {
		t.Fatal(err)
	}
	if code, body := call(owner, http.MethodPut, base+payer+"/rules", `{"approval_above_ulxc":2000000}`); code != http.StatusOK {
		t.Fatalf("PUT rules = %d %s", code, body)
	}

	// Under the ceiling ($0.30): the Approver's approval pays.
	if code, n := pay(3_000_000, "under"); code != http.StatusAccepted || n != 0 {
		t.Fatalf("a payment above the approval amount = %d with %d pay postings, want 202 and none", code, n)
	}
	under, _ := row("under")
	if code, body := call(approver, http.MethodPost, base+"approvals/"+under+"/approve", `{}`); code != http.StatusOK || !strings.Contains(body, `"status":"approved"`) {
		t.Fatalf("the Approver approving under the ceiling = %d %s, want 200 approved", code, body)
	}
	if code, n := pay(3_000_000, "under"); code != http.StatusOK || n != 1 {
		t.Fatalf("the retry under the ceiling = %d with %d pay postings, want 200 and one", code, n)
	}

	// Over the ceiling ($1.00): the Approver's approval leaves the row pending and pays nothing.
	if code, n := pay(10_000_000, "over"); code != http.StatusAccepted || n != 1 {
		t.Fatalf("a payment over the ceiling = %d with %d pay postings, want 202 and still one", code, n)
	}
	over, _ := row("over")
	code, body = call(approver, http.MethodPost, base+"approvals/"+over+"/approve", `{}`)
	var refused struct {
		Code            string `json:"code"`
		CeilingMinor    int64  `json:"approval_ceiling_minor"`
		CeilingCurrency string `json:"approval_ceiling_currency"`
	}
	_ = json.Unmarshal([]byte(body), &refused)
	if code != http.StatusForbidden || refused.Code != "over_approver_ceiling" || refused.CeilingMinor != 50 || refused.CeilingCurrency != "USD" {
		t.Fatalf("the Approver approving over the ceiling = %d %s, want 403 over_approver_ceiling at 50 USD", code, body)
	}
	if code, body := call(approver, http.MethodPost, base+"approvals/decide", `{"approval_ids":["`+over+`"],"decision":"approve"}`); code != http.StatusForbidden ||
		!strings.Contains(body, `"code":"over_approver_ceiling"`) {
		t.Fatalf("the Approver approving over the ceiling in a batch = %d %s, want 403 over_approver_ceiling", code, body)
	}
	if _, status := row("over"); status != "pending" {
		t.Fatalf("after the Approver's approvals over the ceiling the row is %q, want pending", status)
	}
	if code, n := pay(10_000_000, "over"); code != http.StatusAccepted || n != 1 {
		t.Fatalf("the retry after the Approver's refused approval = %d with %d pay postings, want 202 and still one", code, n)
	}

	// The owner has no ceiling: their approval approves it, and the retry pays once.
	if code, body := call(owner, http.MethodPost, base+"approvals/"+over+"/approve", `{}`); code != http.StatusOK || !strings.Contains(body, `"status":"approved"`) {
		t.Fatalf("the owner approving over the Approver's ceiling = %d %s, want 200 approved", code, body)
	}
	if code, n := pay(10_000_000, "over"); code != http.StatusOK || n != 2 {
		t.Fatalf("the retry after the owner's approval = %d with %d pay postings, want 200 and two", code, n)
	}
}
