package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/tenant"
)

// b28347Routes is one workspace with a funded payer, two payees and the agent routes, called as its owner.
func b28347Routes(t *testing.T, ws string) (*pgxpool.Pool, *economy.DualTokenStore, func(method, path, body string) (int, string), string, string, string) {
	t.Helper()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO lxc_balances (workspace_id, balance, cash_backed_ulxc) VALUES ($1, 20000000, 20000000)`, ws); err != nil {
		t.Fatal(err)
	}
	store := economy.NewDualTokenStore(nil, pool, nil)
	r := chi.NewRouter()
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	call := func(method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), owner))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	var ids []string
	for _, name := range []string{"payer", "payee", "other payee"} {
		a, err := store.CreateAgent(ctx, ws, name, "user-owner")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, a.ID)
	}
	if _, err := store.FundAgent(ctx, ws, ids[0], 10_000_000); err != nil {
		t.Fatal(err)
	}
	return pool, store, call, ids[0], ids[1], ids[2]
}

// b28347PaidTo is the µLXC each 'pay' posting into agentID's account moved, oldest first.
func b28347PaidTo(t *testing.T, pool *pgxpool.Pool, agentID string) []int64 {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT amount_ulxc FROM agent_postings WHERE kind = 'pay' AND account = $1
		ORDER BY created_at, entry_id`, "agent:"+agentID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

// B28.347 — a paused schedule's tick writes no posting; resumed, its next tick writes one, and the ticks it missed
// while paused are never paid.
func TestB28347_APausedScheduleTickWritesNoPostingAndResumedTheNextTickWritesOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const ws = "ws-b28347-pause"
	pool, store, call, payer, payee, _ := b28347Routes(t, ws)
	base := "/v1/workspaces/" + ws + "/agents"
	now := time.Now().UTC().Truncate(time.Second)
	first := now.Add(-3*24*time.Hour - time.Hour) // three days and an hour ago: four daily ticks are due
	code, body := call(http.MethodPost, base+"/"+payer+"/schedules",
		`{"to_agent_id":"`+payee+`","amount_ulxc":1000000,"memo":"daily","every":"day","first_run_at":"`+first.Format(time.RFC3339)+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("create schedule = %d %s", code, body)
	}
	var sc economy.AgentSchedule
	if err := json.Unmarshal([]byte(body), &sc); err != nil {
		t.Fatal(err)
	}

	code, body = call(http.MethodPost, base+"/schedules/"+sc.ID+"/pause", "")
	if code != http.StatusOK {
		t.Fatalf("pause = %d %s", code, body)
	}
	var paused economy.AgentSchedule
	if err := json.Unmarshal([]byte(body), &paused); err != nil || !paused.Paused || !paused.Active {
		t.Fatalf("pause answered %s, want the schedule still active and paused", body)
	}
	if res, err := store.RunAgentSchedules(ctx, now); err != nil || res.Paid != 0 {
		t.Fatalf("a paused schedule's run = %+v, %v; want nothing paid", res, err)
	}
	if got := b28347PaidTo(t, pool, payee); len(got) != 0 {
		t.Fatalf("a paused schedule wrote postings %v, want none", got)
	}
	if _, body := call(http.MethodGet, base+"/schedules/"+sc.ID+"/runs", ""); !strings.Contains(body, `"runs":[]`) {
		t.Fatalf("a paused schedule recorded runs: %s", body)
	}

	code, body = call(http.MethodPost, base+"/schedules/"+sc.ID+"/resume", "")
	if code != http.StatusOK {
		t.Fatalf("resume = %d %s", code, body)
	}
	var resumed economy.AgentSchedule
	if err := json.Unmarshal([]byte(body), &resumed); err != nil || resumed.Paused {
		t.Fatalf("resume answered %s, want it running", body)
	}
	// The ticks missed while paused are not paid: the next one is the first on its day that is still to come.
	if want := first.AddDate(0, 0, 4); !resumed.NextRunAt.Equal(want) {
		t.Fatalf("resumed, its next tick is %s, want %s", resumed.NextRunAt, want)
	}
	if res, err := store.RunAgentSchedules(ctx, now); err != nil || res.Paid != 0 {
		t.Fatalf("resumed, a run before its next tick = %+v, %v; want nothing paid", res, err)
	}
	if res, err := store.RunAgentSchedules(ctx, resumed.NextRunAt); err != nil || res.Paid != 1 {
		t.Fatalf("resumed, its next tick = %+v, %v; want one payment", res, err)
	}
	if got := b28347PaidTo(t, pool, payee); len(got) != 1 || got[0] != 1_000_000 {
		t.Fatalf("resumed, the next tick wrote postings %v, want one of 1,000,000", got)
	}
}

// B28.347 — an edited schedule's next tick pays the new amount to the new payee on the new cadence; a schedule may not
// be edited to pay its own payer, and a stopped one cannot be edited.
func TestB28347_AnEditedSchedulePaysTheNewAmountToTheNewPayeeOnTheNewCadence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const ws = "ws-b28347-edit"
	pool, store, call, payer, payee, other := b28347Routes(t, ws)
	base := "/v1/workspaces/" + ws + "/agents"
	t0 := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	code, body := call(http.MethodPost, base+"/"+payer+"/schedules",
		`{"to_agent_id":"`+payee+`","amount_ulxc":1000000,"memo":"weekly","every":"week","first_run_at":"`+t0.Format(time.RFC3339)+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("create schedule = %d %s", code, body)
	}
	var sc economy.AgentSchedule
	if err := json.Unmarshal([]byte(body), &sc); err != nil {
		t.Fatal(err)
	}

	if code, body := call(http.MethodPatch, base+"/schedules/"+sc.ID, `{"to_agent_id":"`+payer+`"}`); code != http.StatusBadRequest {
		t.Fatalf("editing it to pay its own payer = %d %s, want 400", code, body)
	}
	code, body = call(http.MethodPatch, base+"/schedules/"+sc.ID,
		`{"to_agent_id":"`+other+`","amount_ulxc":2500000,"memo":"daily now","every":"day"}`)
	if code != http.StatusOK {
		t.Fatalf("edit = %d %s", code, body)
	}
	var edited economy.AgentSchedule
	if err := json.Unmarshal([]byte(body), &edited); err != nil || edited.ToAgentID != other || edited.AmountULXC != 2_500_000 ||
		edited.Every != "day" || edited.Memo != "daily now" || !edited.NextRunAt.Equal(t0) {
		t.Fatalf("edit answered %s, want the new payee, amount, memo and cadence, its next tick unchanged", body)
	}

	if res, err := store.RunAgentSchedules(ctx, t0.Add(24*time.Hour)); err != nil || res.Paid != 2 {
		t.Fatalf("a day after the first tick = %+v, %v; want two daily payments", res, err)
	}
	if got := b28347PaidTo(t, pool, payee); len(got) != 0 {
		t.Errorf("the old payee was paid %v after the edit, want nothing", got)
	}
	if got := b28347PaidTo(t, pool, other); len(got) != 2 || got[0] != 2_500_000 || got[1] != 2_500_000 {
		t.Errorf("the new payee was paid %v, want two of 2,500,000", got)
	}

	if code, body := call(http.MethodDelete, base+"/schedules/"+sc.ID, ""); code != http.StatusOK {
		t.Fatalf("stop = %d %s", code, body)
	}
	if code, body := call(http.MethodPatch, base+"/schedules/"+sc.ID, `{"amount_ulxc":1}`); code != http.StatusNotFound {
		t.Fatalf("editing a stopped schedule = %d %s, want 404", code, body)
	}
	if code, body := call(http.MethodPost, base+"/schedules/"+sc.ID+"/resume", ""); code != http.StatusNotFound {
		t.Fatalf("resuming a stopped schedule = %d %s, want 404", code, body)
	}
}

// B28.347 — only the schedule's own owner edits, pauses or resumes it. Mounted behind workspaceIsolationMiddleware as
// main.go mounts it: another workspace's owner is refused this workspace's path and finds no such schedule through its
// own, the paying agent's own key is refused, and the schedule is left exactly as it was and still pays as before.
func TestB28347_OnlyTheSchedulesOwnerEditsPausesOrResumesIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const wsA, wsB = "ws-b28347-auth-a", "ws-b28347-auth-b"
	pool, store, ownerCall, payer, payee, other := b28347Routes(t, wsA)
	if err := store.AttachAgentKey(ctx, wsA, payer, "key-b28347-payer"); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(workspaceIsolationMiddleware)
		mountAgentAccountRoutes(authed, store, tenant.NewStore(pool))
	})
	ownerB := &auth.AuthContext{WorkspaceID: wsB, AuthMethod: auth.MethodJWT, UserID: "user-bea", Scopes: []string{auth.ScopeKeys}}
	agentKey := &auth.AuthContext{WorkspaceID: wsA, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-b28347-payer", Scopes: []string{auth.ScopeProxy}}
	call := func(who *auth.AuthContext, method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	t0 := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	code, body := ownerCall(http.MethodPost, "/v1/workspaces/"+wsA+"/agents/"+payer+"/schedules",
		`{"to_agent_id":"`+payee+`","amount_ulxc":1000000,"memo":"daily","every":"day","first_run_at":"`+t0.Format(time.RFC3339)+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("create schedule = %d %s", code, body)
	}
	var sc economy.AgentSchedule
	if err := json.Unmarshal([]byte(body), &sc); err != nil {
		t.Fatal(err)
	}
	schedule := func() economy.AgentSchedule {
		t.Helper()
		all, err := store.ListAgentSchedules(ctx, wsA)
		if err != nil || len(all) != 1 {
			t.Fatalf("A's schedules = %v, %v; want the one", all, err)
		}
		return all[0]
	}
	onA := "/v1/workspaces/" + wsA + "/agents/schedules/" + sc.ID
	onB := "/v1/workspaces/" + wsB + "/agents/schedules/" + sc.ID
	edit := `{"to_agent_id":"` + other + `","amount_ulxc":5000000,"every":"hour"}`
	refused := func(when string) {
		t.Helper()
		before := schedule()
		for _, c := range []struct{ method, suffix, body string }{
			{http.MethodPatch, "", edit}, {http.MethodPost, "/pause", ""}, {http.MethodPost, "/resume", ""},
		} {
			if code, body := call(ownerB, c.method, onA+c.suffix, c.body); code != http.StatusForbidden {
				t.Fatalf("%s, B's owner %s A's schedule%s through A's path = %d %s, want 403", when, c.method, c.suffix, code, body)
			}
			if code, body := call(ownerB, c.method, onB+c.suffix, c.body); code != http.StatusNotFound {
				t.Fatalf("%s, B's owner %s A's schedule%s through B's path = %d %s, want 404", when, c.method, c.suffix, code, body)
			}
			if code, body := call(agentKey, c.method, onA+c.suffix, c.body); code != http.StatusForbidden {
				t.Fatalf("%s, the payer's own key %s its schedule%s = %d %s, want 403", when, c.method, c.suffix, code, body)
			}
		}
		if after := schedule(); !reflect.DeepEqual(after, before) {
			t.Fatalf("%s, after B's owner and the agent's key, the schedule is %+v, want %+v unchanged", when, after, before)
		}
	}

	refused("running")
	if code, body := ownerCall(http.MethodPost, onA+"/pause", ""); code != http.StatusOK {
		t.Fatalf("A's owner pause = %d %s", code, body)
	}
	refused("paused")
	if _, err := store.RunAgentSchedules(ctx, t0); err != nil {
		t.Fatal(err)
	}
	if got := b28347PaidTo(t, pool, payee); len(got) != 0 {
		t.Fatalf("still paused after B's owner and the agent's key tried to resume it, its tick wrote %v, want nothing", got)
	}
	if code, body := ownerCall(http.MethodPost, onA+"/resume", ""); code != http.StatusOK {
		t.Fatalf("A's owner resume = %d %s", code, body)
	}
	if _, err := store.RunAgentSchedules(ctx, t0); err != nil {
		t.Fatal(err)
	}
	if got := b28347PaidTo(t, pool, payee); len(got) != 1 || got[0] != 1_000_000 {
		t.Fatalf("resumed by its owner, its tick paid the payee %v, want one of 1,000,000 as before", got)
	}
	if got := b28347PaidTo(t, pool, other); len(got) != 0 {
		t.Fatalf("the payee B's owner and the agent's key tried to set was paid %v, want nothing", got)
	}
}
