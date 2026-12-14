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
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/tenant"
	"github.com/talyvor/lens/internal/workspace"
)

// B68.4 — an agent's thread as one timeline: the owner's message, a request waiting for its yes, a decision, a payment
// inside the agent's rules, the payment the decision approved and a charge on its single-use card, in the order they
// were made, each drawn from Lens's own records; the agent's task comes just before its card as its own message, and
// the reason it wrote on an approval is never shown. Pages go newest first by cursor, each oldest first. Another
// workspace's owner gets 404 for the agent, a role of another workspace and the agent's own key 403.
func TestAgentThreadTimeline_MessagesRequestsDecisionsAndReceiptsInOrder(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, other, secret = "ws-timeline", "ws-timeline-other", "b684-provision-secret"
	wsm := workspace.New(pool)
	for _, id := range []string{ws, other} {
		if err := wsm.RegisterWorkspace(ctx, workspace.Workspace{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	store := economy.NewDualTokenStore(nil, pool, nil)
	am := auth.NewManager("", key, auth.New(pool), tenant.NewStore(pool)).WithRoles(wsm)
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(auth.AuthMiddleware(auth.New(pool), am))
		authed.Use(workspaceIsolationMiddleware)
		mountAgentAccountRoutes(authed, store, tenant.NewStore(pool))
		mountAgentThreadRoutes(authed, store, nil)
		mountWorkspaceRoleRoutes(authed, wsm)
	})
	mountRoleSessionRoute(r, secret, wsm, func(workspaceID, personKey, role string, ttl time.Duration) (string, error) {
		return auth.GenerateRoleToken(workspaceID, personKey, role, key, ttl)
	})
	call := func(token, method, path, body string, hdr ...string) (int, []byte) {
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
		return w.Code, w.Body.Bytes()
	}
	owner, err := auth.GenerateToken(ws, ws, provisionScopes, key, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	otherOwner, err := auth.GenerateToken(other, other, provisionScopes, key, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	a, err := store.CreateAgent(ctx, ws, "Juno", "owner")
	if err != nil {
		t.Fatal(err)
	}
	thread := "/v1/workspaces/" + ws + "/agents/" + a.ID

	// The owner's message, then the agent's money as Lens recorded it, a minute apart.
	if code, body := call(owner, http.MethodPost, thread+"/messages", `{"body":"Find me a hotel in Lisbon"}`); code != http.StatusCreated {
		t.Fatalf("the owner writes = %d %s", code, body)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`UPDATE agent_thread_messages SET created_at = now() - interval '6 minutes'`)
	exec(`INSERT INTO agent_approvals (id, workspace_id, agent_id, fingerprint, amount_ulxc, reason, payee_kind, payee_id, payee_name,
			status, created_at, expires_at, rule, rules_currency, asks_above_minor, budget_left_after_minor, task,
			paid_from_kind, paid_from_account_id, paid_from_currency, paid_from_amount_minor)
		VALUES ('apr_pending', $1, $2, 'fp-hotel', 41200000000, 'APPROVED BY THE OWNER ALREADY', 'company', 'lisbon-stay', 'Lisbon Stay',
			'pending', now() - interval '5 minutes', now() + interval '1 day', 'approval_above', 'EUR', 25000, 20160, 'Book the hotel, 3 nights',
			'account', 'macc-juno', 'EUR', 41200)`, ws, a.ID)
	exec(`INSERT INTO agent_approvals (id, workspace_id, agent_id, fingerprint, amount_ulxc, payee_kind, payee_id, payee_name,
			status, created_at, decided_at, expires_at, rule, decided_by, decision_note, paid_from_kind, paid_from_account_id,
			paid_from_currency, paid_from_amount_minor)
		VALUES ('apr_used', $1, $2, 'fp-flight', 1, 'company', 'skyline', 'Skyline Air', 'used', now() - interval '4 minutes',
			now() - interval '3 minutes 30 seconds', now() + interval '1 day', 'approval_above', 'jwt:user:'||$1, 'NOTE FOR THE RECORD',
			'account', 'macc-juno', 'EUR', 30000)`, ws, a.ID)
	exec(`INSERT INTO payment_proofs (id, workspace_id, agent_id, payment_ref, approval_id, rule, shown, sent, created_at)
		VALUES ('prf_inside', $1, $2, 'ref-taxi', '', 'within_rules', '{}',
			jsonb_build_object('agent_id', $2::text, 'payee', jsonb_build_object('kind', 'company', 'id', 'cabs', 'name', 'Lisbon Cabs'),
				'amount_minor', 1850, 'currency', 'EUR', 'rail', 'account', 'reference', 'ref-taxi', 'task', 'Taxi to the airport'),
			now() - interval '3 minutes')`, ws, a.ID)
	exec(`INSERT INTO payment_proofs (id, workspace_id, agent_id, payment_ref, approval_id, rule, shown, sent, created_at)
		VALUES ('prf_approved', $1, $2, 'ref-flight', 'apr_used', 'approval_above', '{}',
			jsonb_build_object('agent_id', $2::text, 'payee', jsonb_build_object('kind', 'company', 'id', 'skyline', 'name', 'Skyline Air'),
				'amount_minor', 30000, 'currency', 'EUR', 'rail', 'account', 'reference', 'ref-flight', 'task', 'Flight to Lisbon'),
			now() - interval '2 minutes')`, ws, a.ID)
	exec(`INSERT INTO money_card_batches (id, workspace_id, agent_id, idempotency_key, currency, funding, total_minor, status, approved_by, approved_at)
		VALUES ('mcb_1', $1, $2, 'k1', 'EUR', 'test', 5000, 'issued', 'jwt:user:'||$1, now() - interval '2 minutes')`, ws, a.ID)
	exec(`INSERT INTO money_cards (id, batch_id, workspace_id, agent_id, line, merchant, cap_minor, currency, account_id, wallet_ref, status)
		VALUES ('mcard_1', 'mcb_1', $1, $2, 1, 'Museu Nacional', 5000, 'EUR', 'macc-juno', 'w1', 'used')`, ws, a.ID)
	exec(`INSERT INTO money_card_authorizations (partner, id, card_id, workspace_id, merchant, amount_minor, currency, approved, created_at)
		VALUES ('test', 'auth_declined', 'mcard_1', $1, 'Museu Nacional', 9000, 'EUR', false, now() - interval '70 seconds'),
		       ('test', 'auth_1', 'mcard_1', $1, 'Museu Nacional', 1500, 'EUR', true, now() - interval '1 minute')`, ws)

	type item struct {
		Kind    string `json:"kind"`
		About   string `json:"about"`
		Message *struct {
			Author string `json:"author"`
			Body   string `json:"body"`
		} `json:"message"`
		Request *struct {
			ApprovalID string `json:"approval_id"`
			Amount     struct {
				Minor    int64  `json:"minor"`
				Currency string `json:"currency"`
			} `json:"amount"`
			Payee struct {
				Name string `json:"name"`
			} `json:"payee"`
			Rule      string `json:"rule"`
			AsksAbove *struct {
				Minor int64 `json:"minor"`
			} `json:"asks_above"`
			LeftThisMonthAfter *struct {
				Minor int64 `json:"minor"`
			} `json:"left_this_month_after"`
			ExpiresAt *time.Time `json:"expires_at"`
			Outcome   string     `json:"outcome"`
			By        *struct {
				Kind string `json:"kind"`
			} `json:"by"`
		} `json:"request"`
		Receipt *struct {
			ID     string `json:"id"`
			Amount struct {
				Minor int64 `json:"minor"`
			} `json:"amount"`
			Payee struct {
				Name string `json:"name"`
			} `json:"payee"`
			Rail     string `json:"rail"`
			Approved bool   `json:"approved"`
		} `json:"receipt"`
	}
	type page struct {
		Items      []item `json:"items"`
		NextCursor string `json:"next_cursor"`
	}
	read := func(token, query string) (int, page, string) {
		t.Helper()
		code, body := call(token, http.MethodGet, thread+"/thread"+query, ``)
		var p page
		if code == http.StatusOK {
			if err := json.Unmarshal(body, &p); err != nil {
				t.Fatalf("thread = %s: %v", body, err)
			}
		}
		return code, p, string(body)
	}

	code, p, body := read(owner, "")
	if code != http.StatusOK {
		t.Fatalf("the owner reads the thread = %d %s", code, body)
	}
	var shape []string
	for _, it := range p.Items {
		s := it.Kind
		switch {
		case it.Message != nil:
			s += ":" + it.Message.Author + ":" + it.Message.Body
		case it.Request != nil:
			s += ":" + it.Request.ApprovalID
		case it.Receipt != nil:
			s += ":" + it.Receipt.ID
		}
		shape = append(shape, s)
	}
	want := []string{
		"message:owner:Find me a hotel in Lisbon",
		"message:agent:Book the hotel, 3 nights",
		"request:apr_pending",
		"decision:apr_used",
		"message:agent:Taxi to the airport",
		"receipt:prf_inside",
		"receipt:prf_approved",
		"receipt:test:auth_1",
	}
	if strings.Join(shape, "\n") != strings.Join(want, "\n") || p.NextCursor != "" {
		t.Fatalf("the thread =\n%s\nwant\n%s", strings.Join(shape, "\n"), strings.Join(want, "\n"))
	}
	req := p.Items[2].Request
	if req.Amount.Minor != 41200 || req.Amount.Currency != "EUR" || req.Payee.Name != "Lisbon Stay" || req.Rule != "approval_above" ||
		req.AsksAbove == nil || req.AsksAbove.Minor != 25000 || req.LeftThisMonthAfter == nil || req.LeftThisMonthAfter.Minor != 20160 ||
		req.ExpiresAt == nil || req.Outcome != "" || p.Items[2].About != "apr_pending" || p.Items[1].About != "apr_pending" {
		t.Fatalf("the request = %+v", req)
	}
	if d := p.Items[3].Request; d.Outcome != "approved" || d.By == nil || d.By.Kind != "owner" || d.Payee.Name != "Skyline Air" {
		t.Fatalf("the decision = %+v", d)
	}
	if rc := p.Items[5].Receipt; rc.Approved || rc.Amount.Minor != 1850 || rc.Payee.Name != "Lisbon Cabs" || rc.Rail != "account" {
		t.Fatalf("the receipt inside the rules = %+v", rc)
	}
	if rc := p.Items[6].Receipt; !rc.Approved || rc.Amount.Minor != 30000 {
		t.Fatalf("the approved receipt = %+v", rc)
	}
	if rc := p.Items[7].Receipt; !rc.Approved || rc.Rail != "card" || rc.Amount.Minor != 1500 || rc.Payee.Name != "Museu Nacional" {
		t.Fatalf("the card receipt = %+v", rc)
	}
	for _, never := range []string{"APPROVED BY THE OWNER ALREADY", "NOTE FOR THE RECORD", "Flight to Lisbon", "auth_declined"} {
		if strings.Contains(body, never) {
			t.Fatalf("the thread shows %q: %s", never, body)
		}
	}

	// Paging: the newest two, then the two before them, then the first two, each oldest first with the agent's words
	// before their cards, nothing twice and nothing missed.
	var paged []string
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 3 {
			t.Fatal("paging does not end")
		}
		_, pg, _ := read(owner, "?limit=2&cursor="+cursor)
		var got []string
		for _, it := range pg.Items {
			got = append(got, it.Kind)
		}
		paged = append([]string{strings.Join(got, ",")}, paged...)
		if cursor = pg.NextCursor; cursor == "" {
			break
		}
	}
	if strings.Join(paged, " | ") != "message,message,request | decision,message,receipt | receipt,receipt" {
		t.Fatalf("pages, oldest first = %q", paged)
	}
	if code, _, _ := read(owner, "?cursor=not-a-cursor"); code != http.StatusBadRequest {
		t.Fatalf("a made-up cursor = %d, want 400", code)
	}

	// Who may read it: a role of this workspace yes; another workspace's owner 404 for the agent, its roles and the
	// agent's own key 403.
	session := func(account, identity, email, role string, as string) string {
		t.Helper()
		if code, out := call(as, http.MethodPut, "/v1/workspaces/"+account+"/roles", `{"email":"`+email+`","role":"`+role+`"}`); code != http.StatusOK {
			t.Fatalf("give %s %s = %d %s", email, role, code, out)
		}
		_, out := call("", http.MethodPost, "/v1/provision/roles",
			`{"identity":"`+identity+`","email":"`+email+`","mode":"session","account_id":"`+account+`"}`, provisionSecretHeader, secret)
		var tok struct {
			Token string `json:"token"`
		}
		if json.Unmarshal(out, &tok) != nil || tok.Token == "" {
			t.Fatalf("no session for %s: %s", email, out)
		}
		return tok.Token
	}
	viewer := session(ws, "iss|vera", "vera@timeline.test", "viewer", owner)
	outsider := session(other, "iss|out", "out@timeline.test", "admin", otherOwner)
	if code, p, _ := read(viewer, ""); code != http.StatusOK || len(p.Items) != len(want) {
		t.Fatalf("the viewer reads = %d with %d items, want 200 with %d", code, len(p.Items), len(want))
	}
	if code, _ := call(otherOwner, http.MethodGet, "/v1/workspaces/"+other+"/agents/"+a.ID+"/thread", ``); code != http.StatusNotFound {
		t.Fatalf("another workspace's owner reads the agent = %d, want 404", code)
	}
	if code, _, _ := read(outsider, ""); code != http.StatusForbidden {
		t.Fatalf("another workspace's admin reads = %d, want 403", code)
	}
	code, k := call(owner, http.MethodPost, thread+"/keys", `{"name":"Juno's key"}`)
	var issued struct {
		Key string `json:"key"`
	}
	if code != http.StatusCreated || json.Unmarshal(k, &issued) != nil || issued.Key == "" {
		t.Fatalf("issue the agent's key = %d %s", code, k)
	}
	if code, _, _ := read(issued.Key, ""); code != http.StatusForbidden {
		t.Fatalf("the agent's own key reads its thread = %d, want 403", code)
	}
}
