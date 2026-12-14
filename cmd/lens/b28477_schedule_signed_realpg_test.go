package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/devicekey"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/tenant"
)

// b28477Keyed is one workspace with a funded payer, two payees and the agent routes, whose owner's phone holds a device
// key: call is the owner (under an Idempotency-Key when given one), signed(path, over, set) is set with an assertion over path's challenge for the body over.
func b28477Keyed(t *testing.T, ws string) (pool *pgxpool.Pool, store *economy.DualTokenStore, call func(method, path, body string, idempotencyKey ...string) (int, string),
	signed func(challengePath, over, set string) string, payer, payee, other string) {
	t.Helper()
	pool = agentRoutesDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO lxc_balances (workspace_id, balance, cash_backed_ulxc) VALUES ($1, 20000000, 20000000)`, ws); err != nil {
		t.Fatal(err)
	}
	store = economy.NewDualTokenStore(nil, pool, nil)
	store.SetDeviceKeys(devicekey.Verifier{AllowTest: true})
	r := chi.NewRouter()
	mountDeviceKeyRoutes(r, store)
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}
	call = func(method, path, body string, idempotencyKey ...string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		for _, k := range idempotencyKey {
			req.Header.Set("Idempotency-Key", k)
		}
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

	b64 := base64.RawURLEncoding.EncodeToString
	phone, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&phone.PublicKey)
	sign := func(challenge string) string {
		h := sha256.Sum256(devicekey.Message(challenge))
		sig, _ := ecdsa.SignASN1(rand.Reader, phone, h[:])
		return b64(sig)
	}
	_, body := call(http.MethodPost, "/v1/money/devices/challenge", "")
	var ch map[string]any
	_ = json.Unmarshal([]byte(body), &ch)
	reg, _ := ch["challenge"].(string)
	code, body := call(http.MethodPost, "/v1/money/devices", jsonOf(map[string]string{"platform": "test", "name": "owner's phone",
		"public_key": b64(spki), "challenge": reg, "signature": sign(reg), "attestation": ""}))
	var dev map[string]any
	if err := json.Unmarshal([]byte(body), &dev); code != http.StatusCreated || err != nil {
		t.Fatalf("register device = %d %s", code, body)
	}
	signed = func(challengePath, over, set string) string {
		t.Helper()
		code, body := call(http.MethodPost, challengePath, over)
		var c map[string]any
		if err := json.Unmarshal([]byte(body), &c); code != http.StatusOK || err != nil {
			t.Fatalf("challenge %s for %s = %d %s", challengePath, over, code, body)
		}
		challenge := c["challenge"].(string)
		assertion := jsonOf(map[string]string{"device_id": dev["id"].(string), "challenge": challenge, "signature": sign(challenge)})
		if set == "" || set == "{}" {
			return `{"assertion":` + assertion + `}`
		}
		return strings.TrimSuffix(set, "}") + `,"assertion":` + assertion + `}`
	}
	return pool, store, call, signed, ids[0], ids[1], ids[2]
}

// B28.477 — once the workspace has a key, creating a schedule takes the owner's signature over exactly that schedule:
// unsigned, or signed over another one, it is 403 and no schedule is made and nothing is paid; signed, it is made and pays.
func TestB28477_CreatingAScheduleIsSignedOnceTheWorkspaceHasAKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const ws = "ws-b28477-create"
	pool, store, call, signed, payer, payee, _ := b28477Keyed(t, ws)
	base := "/v1/workspaces/" + ws + "/agents"
	t0 := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	want := `{"to_agent_id":"` + payee + `","amount_ulxc":1000000,"memo":"weekly","every":"week","first_run_at":"` + t0.Format(time.RFC3339) + `"}`
	bigger := strings.Replace(want, "1000000", "9000000", 1)
	schedules := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_payment_schedules WHERE workspace_id = $1`, ws).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if code, out := call(http.MethodPost, base+"/"+payer+"/schedules", want); code != http.StatusForbidden || schedules() != 0 {
		t.Fatalf("create unsigned = %d %s, %d schedules; want 403 and none", code, out, schedules())
	}
	for name, body := range map[string]string{
		"signed over a bigger schedule":  signed(base+"/"+payer+"/schedules/challenge", bigger, want),
		"signed over another first date": signed(base+"/"+payer+"/schedules/challenge", strings.Replace(want, "2026-12-07", "2026-12-08", 1), want),
	} {
		if code, out := call(http.MethodPost, base+"/"+payer+"/schedules", body); code != http.StatusForbidden || schedules() != 0 {
			t.Fatalf("create %s = %d %s, %d schedules; want 403 and none", name, code, out, schedules())
		}
	}
	if res, err := store.RunAgentSchedules(ctx, t0.Add(time.Hour)); err != nil || res.Paid != 0 || len(b28347PaidTo(t, pool, payee)) != 0 {
		t.Fatalf("after the refused creates a run = %+v, %v, paid %v; want nothing", res, err, b28347PaidTo(t, pool, payee))
	}

	code, out := call(http.MethodPost, base+"/"+payer+"/schedules", signed(base+"/"+payer+"/schedules/challenge", want, want))
	if code != http.StatusCreated || schedules() != 1 {
		t.Fatalf("create, signed = %d %s, %d schedules; want 201 and one", code, out, schedules())
	}
	// Retried under the Idempotency-Key that made it, it needs no second signature and makes nothing new; another
	// body under that key — a listing's schedule, which is never made under a key — is still signed.
	keyed := func(body string) (int, string) {
		t.Helper()
		return call(http.MethodPost, base+"/"+payer+"/schedules", body, "b28477-once")
	}
	if code, out := keyed(signed(base+"/"+payer+"/schedules/challenge", want, want)); code != http.StatusCreated {
		t.Fatalf("create, signed, under a key = %d %s", code, out)
	}
	if code, out := keyed(want); code != http.StatusCreated || schedules() != 2 {
		t.Fatalf("the keyed create retried unsigned = %d %s, %d schedules; want 201 and still two", code, out, schedules())
	}
	if code, out := keyed(`{"to_listing_id":"lst_any","amount_ulxc":9000000,"every":"hour"}`); code != http.StatusForbidden || schedules() != 2 {
		t.Fatalf("a listing schedule, unsigned, under the key that made one = %d %s, %d schedules; want 403 and still two", code, out, schedules())
	}
	if res, err := store.RunAgentSchedules(ctx, t0.Add(time.Hour)); err != nil || res.Paid != 2 {
		t.Fatalf("the signed schedules' first tick = %+v, %v; want two payments", res, err)
	}
	if got := b28347PaidTo(t, pool, payee); len(got) != 2 || got[0] != 1_000_000 || got[1] != 1_000_000 {
		t.Fatalf("the signed schedules wrote postings %v, want two of 1,000,000", got)
	}
}

// B28.477 — once the workspace has a key, an edit that lets a schedule pay more (a bigger amount, another payee, a
// faster cadence, a later end) and resuming it are signed over exactly that act; unsigned, or signed over another, they
// are 403 and the schedule is unchanged and pays as before. A smaller amount, a slower cadence, an earlier end and
// pausing apply at once. (A workspace with no key edits and resumes at once, as TestB28347_* prove.)
func TestB28477_LooseningOrResumingAScheduleIsSignedAndTighteningAppliesAtOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const ws = "ws-b28477-edit"
	pool, store, call, signed, payer, payee, other := b28477Keyed(t, ws)
	base := "/v1/workspaces/" + ws + "/agents"
	t0 := time.Now().UTC().Truncate(time.Second).Add(48 * time.Hour)
	end := t0.AddDate(0, 3, 0)
	sc, err := store.CreateAgentSchedule(ctx, ws, payer, payee, 3_000_000, "daily", "day", t0)
	if err != nil {
		t.Fatal(err)
	}
	path := base + "/schedules/" + sc.ID
	read := func() economy.AgentSchedule {
		t.Helper()
		var got economy.AgentSchedule
		if err := pool.QueryRow(ctx, `SELECT to_agent_id, amount_ulxc, every, next_run_at, end_at, paused FROM agent_payment_schedules WHERE id = $1`,
			sc.ID).Scan(&got.ToAgentID, &got.AmountULXC, &got.Every, &got.NextRunAt, &got.EndAt, &got.Paused); err != nil {
			t.Fatal(err)
		}
		return got
	}

	// Tightening applies at once: a smaller amount, a slower cadence, an end, an earlier end.
	for _, edit := range []string{`{"amount_ulxc":1000000}`, `{"every":"week"}`, `{"end_at":"` + end.Format(time.RFC3339) + `"}`,
		`{"end_at":"` + end.AddDate(0, -1, 0).Format(time.RFC3339) + `"}`} {
		if code, out := call(http.MethodPatch, path, edit); code != http.StatusOK {
			t.Fatalf("tightening %s, unsigned = %d %s, want 200 at once", edit, code, out)
		}
	}
	end = end.AddDate(0, -1, 0)
	kept := func(when string) {
		t.Helper()
		if got := read(); got.ToAgentID != payee || got.AmountULXC != 1_000_000 || got.Every != "week" || got.EndAt == nil || !got.EndAt.Equal(end) ||
			!got.NextRunAt.Equal(t0) {
			t.Fatalf("%s the schedule is %+v, want 1,000,000 to the payee weekly from %s until %s", when, got, t0, end)
		}
	}
	kept("tightened,")

	// Loosening, unsigned or signed over another edit, is refused and changes nothing.
	later := `{"end_at":"` + end.AddDate(0, 1, 0).Format(time.RFC3339) + `"}`
	refused := func(name, edit string) {
		t.Helper()
		if code, out := call(http.MethodPatch, path, edit); code != http.StatusForbidden {
			t.Fatalf("%s = %d %s, want 403", name, code, out)
		}
		kept(name + ",")
	}
	refused("a bigger amount, unsigned", `{"amount_ulxc":5000000}`)
	refused("another payee, unsigned", `{"to_agent_id":"`+other+`"}`)
	refused("a faster cadence, unsigned", `{"every":"hour"}`)
	refused("a later end, unsigned", later)
	refused("an earlier next tick, unsigned", `{"next_run_at":"`+t0.Add(-time.Hour).Format(time.RFC3339)+`"}`)
	refused("a bigger amount, signed over a smaller one", signed(path+"/challenge", `{"amount_ulxc":2000000}`, `{"amount_ulxc":5000000}`))
	refused("another payee, signed over a bigger amount", signed(path+"/challenge", `{"amount_ulxc":5000000}`, `{"to_agent_id":"`+other+`"}`))
	if res, err := store.RunAgentSchedules(ctx, t0.Add(time.Hour)); err != nil || res.Paid != 1 {
		t.Fatalf("after the refused edits its first tick = %+v, %v; want one payment", res, err)
	}
	if got := b28347PaidTo(t, pool, payee); len(got) != 1 || got[0] != 1_000_000 {
		t.Fatalf("after the refused edits the payee was paid %v, want one of 1,000,000", got)
	}
	if got := b28347PaidTo(t, pool, other); len(got) != 0 {
		t.Fatalf("after the refused edits the other payee was paid %v, want nothing", got)
	}

	// Signed over exactly that edit, it applies.
	edit := `{"to_agent_id":"` + other + `","amount_ulxc":2000000}`
	if code, out := call(http.MethodPatch, path, signed(path+"/challenge", edit, edit)); code != http.StatusOK {
		t.Fatalf("another payee and a bigger amount, signed = %d %s, want 200", code, out)
	}
	if got := read(); got.ToAgentID != other || got.AmountULXC != 2_000_000 {
		t.Fatalf("signed, the schedule is %+v, want 2,000,000 to the other payee", got)
	}

	// Pausing is at once; resuming is signed.
	if code, out := call(http.MethodPost, path+"/pause", ""); code != http.StatusOK || !read().Paused {
		t.Fatalf("pause, unsigned = %d %s, want 200 at once", code, out)
	}
	for name, body := range map[string]string{
		"unsigned":                        "",
		"signed over an edit's challenge": signed(path+"/challenge", `{}`, ""),
	} {
		if code, out := call(http.MethodPost, path+"/resume", body); code != http.StatusForbidden || !read().Paused {
			t.Fatalf("resume %s = %d %s, want 403 and still paused", name, code, out)
		}
	}
	if res, err := store.RunAgentSchedules(ctx, t0.AddDate(0, 0, 7).Add(time.Hour)); err != nil || res.Paid != 0 {
		t.Fatalf("still paused, a run = %+v, %v; want nothing paid", res, err)
	}
	if code, out := call(http.MethodPost, path+"/resume", signed(path+"/resume/challenge", "", "")); code != http.StatusOK || read().Paused {
		t.Fatalf("resume, signed = %d %s, want 200 and running", code, out)
	}
}
