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

// B68.5 — the chat list: an agent with a request waiting comes first though its request is the oldest item, then the
// newest first — a new agent with no money, a Room with its tasks and the money its wallet holds, an agent that paid,
// a paused agent — and Talyvor Help last. The unread count moves with the caller's read marker. Another workspace sees
// none of it, and an agent's own key gets 403.
func TestChatList_WaitingFirstThenNewestRoomsAndHelpLast(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, other = "ws-chats", "ws-chats-other"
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
	})
	call := func(token, method, path, body string) (int, []byte) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.Bytes()
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	owner, err := auth.GenerateToken(ws, ws, provisionScopes, key, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	otherOwner, err := auth.GenerateToken(other, other, provisionScopes, key, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE workspaces SET plan = 'business_group' WHERE id = $1`, ws)
	agent := func(name string) economy.Agent {
		t.Helper()
		a, err := store.CreateAgent(ctx, ws, name, "owner")
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	juno, pixel, desk := agent("Juno"), agent("Pixel"), agent("Desk")
	exec(`UPDATE agent_accounts SET created_at = now() - interval '1 hour' WHERE workspace_id = $1`, ws)
	exec(`INSERT INTO lxc_balances (workspace_id, balance) VALUES ($1, 100000000000)`, ws)
	for _, id := range []string{juno.ID, pixel.ID, desk.ID} {
		if _, err := store.FundAgent(ctx, ws, id, 1_000_000_000); err != nil {
			t.Fatal(err)
		}
	}

	// Juno: an agent message a quarter of an hour ago, then a request for €412.00 waiting ten minutes.
	if _, err := store.PostThreadMessage(ctx, ws, juno.ID, economy.ThreadAgent, juno.ID, "I found a hotel.\nIt is in Alfama."); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE agent_thread_messages SET created_at = now() - interval '15 minutes'`)
	exec(`INSERT INTO agent_approvals (id, workspace_id, agent_id, fingerprint, amount_ulxc, payee_kind, payee_id, payee_name,
			status, created_at, expires_at, rule, paid_from_kind, paid_from_account_id, paid_from_currency, paid_from_amount_minor)
		VALUES ('apr_wait', $1, $2, 'fp-hotel', 1, 'company', 'lisbon-stay', 'Lisbon Stay', 'pending', now() - interval '10 minutes',
			now() + interval '1 day', 'approval_above', 'account', 'macc-juno', 'EUR', 41200)`, ws, juno.ID)
	// Pixel paid £86.00 five minutes ago, inside its rules.
	exec(`INSERT INTO payment_proofs (id, workspace_id, agent_id, payment_ref, approval_id, rule, shown, sent, created_at)
		VALUES ('prf_print', $1, $2, 'ref-print', '', 'within_rules', '{}',
			jsonb_build_object('agent_id', $2::text, 'payee', jsonb_build_object('kind', 'company', 'id', 'hp', 'name', 'Harbour Print Co'),
				'amount_minor', 8600, 'currency', 'GBP', 'rail', 'account', 'reference', 'ref-print'),
			now() - interval '5 minutes')`, ws, pixel.ID)
	// Desk was paused twenty minutes ago. Nova is new, with no money.
	exec(`UPDATE agent_accounts SET paused_at = now() - interval '20 minutes' WHERE id = $1`, desk.ID)
	nova := agent("Nova")
	// A Room the workspace is in, active a minute ago: five tasks, two taken by a member, its wallet holding $1,240.00
	// of credits. A Room it is not in, which only the other workspace is in.
	exec(`INSERT INTO agent_accounts (id, workspace_id, name, owner_user_id, kind) VALUES ('agt_room_wallet', $1, 'Room: Lisbon trip', 'owner', 'room')`, ws)
	if _, err := store.FundAgent(ctx, ws, "agt_room_wallet", 12_400_000_000); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO rooms (id, owner_workspace_id, title, wallet_agent_id, last_activity_at)
		VALUES ('room_lisbon', $1, 'Lisbon trip', 'agt_room_wallet', now() - interval '1 minute'),
		       ('room_elsewhere', $2, 'Elsewhere', NULL, now())`, ws, other)
	exec(`INSERT INTO room_members (room_id, workspace_id, role, terms_version) VALUES ('room_lisbon', $1, 'owner', 1),
		('room_elsewhere', $2, 'owner', 1)`, ws, other)
	exec(`INSERT INTO room_tasks (id, room_id, poster_workspace_id, title, size, points, claimant_workspace_id, claimed_at)
		SELECT 'task_' || n, 'room_lisbon', $1, 'Task ' || n, 's', 1, CASE WHEN n <= 2 THEN $1 END, CASE WHEN n <= 2 THEN now() END
		FROM generate_series(1, 5) n`, ws)

	type row struct {
		Kind    string `json:"kind"`
		ID      string `json:"id"`
		Name    string `json:"name"`
		Colour  string `json:"colour"`
		State   string `json:"state"`
		Line    string `json:"line"`
		Preview string `json:"preview"`
		Waiting int    `json:"waiting"`
		Unread  int    `json:"unread"`
	}
	list := func(token, account string) (int, []row, string) {
		t.Helper()
		code, out := call(token, http.MethodGet, "/v1/workspaces/"+account+"/chats", "")
		var l struct {
			Chats []row `json:"chats"`
		}
		if code == http.StatusOK {
			if err := json.Unmarshal(out, &l); err != nil {
				t.Fatalf("the list: %v %s", err, out)
			}
		}
		return code, l.Chats, string(out)
	}
	shape := func(rows []row) string {
		var s []string
		for _, r := range rows {
			s = append(s, strings.Join([]string{r.Kind, r.Name, r.State, r.Line, r.Preview}, " | "))
		}
		return strings.Join(s, "\n")
	}

	code, rows, body := list(owner, ws)
	if code != http.StatusOK {
		t.Fatalf("the owner's chat list = %d %s", code, body)
	}
	want := strings.Join([]string{
		"agent | Juno | active | request | Needs your yes · €412.00",
		"agent | Nova | new | new | Ready. Add money to start",
		"room | Lisbon trip |  | room | 2 of 5 tasks taken · $1,240.00 held",
		"agent | Pixel | active | receipt | Paid £86.00 to Harbour Print Co",
		"agent | Desk | paused | paused | Paused. It pays nothing",
		"help | Talyvor Help |  | help | Ask how anything in Talyvor works",
	}, "\n")
	if got := shape(rows); got != want {
		t.Fatalf("the chat list =\n%s\nwant\n%s", got, want)
	}
	if rows[0].Waiting != 1 || rows[0].Unread != 1 || rows[0].Colour == "" || rows[3].Waiting != 0 {
		t.Fatalf("Juno's row = %+v, Pixel's = %+v", rows[0], rows[3])
	}

	// The unread count moves with the read marker: read, then nothing is new; the agent writes again, one is.
	if code, out := call(owner, http.MethodPost, "/v1/workspaces/"+ws+"/agents/"+juno.ID+"/read", ""); code != http.StatusOK {
		t.Fatalf("read Juno's thread = %d %s", code, out)
	}
	if _, rows, _ = list(owner, ws); rows[0].Unread != 0 {
		t.Fatalf("Juno's unread after reading = %d, want 0", rows[0].Unread)
	}
	if _, err := store.PostThreadMessage(ctx, ws, juno.ID, economy.ThreadAgent, juno.ID, "Shall I book it?"); err != nil {
		t.Fatal(err)
	}
	if _, rows, _ = list(owner, ws); rows[0].Unread != 1 || rows[0].Line != "request" {
		t.Fatalf("Juno's row after its new message = %+v, want 1 unread and the request still its line", rows[0])
	}

	// Another workspace sees none of it: its own list holds only its Room and Help, and this one's answers 403.
	code, rows, body = list(otherOwner, other)
	if code != http.StatusOK || shape(rows) != "room | Elsewhere |  | room | $0.00 held\nhelp | Talyvor Help |  | help | Ask how anything in Talyvor works" {
		t.Fatalf("the other workspace's list = %d\n%s", code, shape(rows))
	}
	for _, never := range []string{"Juno", "Lisbon", "Harbour"} {
		if strings.Contains(body, never) {
			t.Fatalf("the other workspace's list shows %q: %s", never, body)
		}
	}
	if code, _, _ := list(otherOwner, ws); code != http.StatusForbidden {
		t.Fatalf("another workspace's owner reads this list = %d, want 403", code)
	}

	// An agent's own key gets 403.
	code, k := call(owner, http.MethodPost, "/v1/workspaces/"+ws+"/agents/"+nova.ID+"/keys", `{"name":"Nova's key"}`)
	var issued struct {
		Key string `json:"key"`
	}
	if code != http.StatusCreated || json.Unmarshal(k, &issued) != nil || issued.Key == "" {
		t.Fatalf("issue the agent's key = %d %s", code, k)
	}
	if code, _, _ := list(issued.Key, ws); code != http.StatusForbidden {
		t.Fatalf("an agent's own key reads the chat list = %d, want 403", code)
	}
}
