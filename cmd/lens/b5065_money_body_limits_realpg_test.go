package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/tenant"
)

// B50.65 — a payment's memo lands in agent_postings.ref, a ledger nothing may ever delete from, so it is at most 200
// characters: a longer one is refused in words and posts nothing, never cut. And a money route's body is small: one
// over the cap is refused 413 before anything is read into the ledger.

func b5065Router(t *testing.T, ws string) (http.Handler, *pgxpool.Pool, string, string) {
	t.Helper()
	pool := agentRoutesDB(t)
	if _, err := pool.Exec(context.Background(), `INSERT INTO lxc_balances (workspace_id, balance, cash_backed_ulxc) VALUES ($1, 20000000, 20000000)`, ws); err != nil {
		t.Fatal(err)
	}
	store := economy.NewDualTokenStore(nil, pool, nil)
	r := chi.NewRouter()
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	agent := func(name string, fund int64) string {
		a, err := store.CreateAgent(context.Background(), ws, name, "user-owner")
		if err != nil {
			t.Fatal(err)
		}
		if fund > 0 {
			if _, err := store.FundAgent(context.Background(), ws, a.ID, fund); err != nil {
				t.Fatal(err)
			}
		}
		return a.ID
	}
	return r, pool, agent("payer", 10_000_000), agent("payee", 0)
}

func b5065Post(r http.Handler, ws, path, body string) (int, string) {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req = req.WithContext(auth.WithAuthContext(req.Context(),
		&auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func b5065Rows(t *testing.T, pool *pgxpool.Pool, ws string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM agent_postings WHERE workspace_id = $1`, ws).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestB5065_AMemoOver200CharactersIsRefusedAndPostsNothing(t *testing.T) {
	t.Parallel()
	const ws = "ws-b5065-memo"
	r, pool, payer, payee := b5065Router(t, ws)
	before := b5065Rows(t, pool, ws)
	pay := func(memo string) (int, string) {
		return b5065Post(r, ws, "/v1/workspaces/"+ws+"/agents/"+payer+"/pay",
			`{"to_agent_id":"`+payee+`","amount_ulxc":1000000,"memo":"`+memo+`"}`)
	}
	if code, body := pay(strings.Repeat("é", 201)); code != http.StatusBadRequest || !strings.Contains(body, "200 characters") {
		t.Fatalf("a 201-character memo = %d %s, want 400 saying a memo is at most 200 characters", code, body)
	}
	if after := b5065Rows(t, pool, ws); after != before {
		t.Fatalf("the refused payment wrote %d ledger rows", after-before)
	}
	memo := strings.Repeat("é", 200)
	if code, body := pay(memo); code != http.StatusOK {
		t.Fatalf("a 200-character memo = %d %s, want 200", code, body)
	}
	var ref string
	if err := pool.QueryRow(context.Background(), `SELECT ref FROM agent_postings WHERE account = $1 AND kind = 'pay'`,
		"agent:"+payer).Scan(&ref); err != nil {
		t.Fatal(err)
	}
	if ref != memo {
		t.Errorf("the posting's ref is %d characters, want the 200-character memo kept whole", len([]rune(ref)))
	}
}

func TestB5065_AnOversizedBodyOnFundIsRefused413AndWritesNothing(t *testing.T) {
	t.Parallel()
	const ws = "ws-b5065-fund"
	r, pool, payer, _ := b5065Router(t, ws)
	before := b5065Rows(t, pool, ws)
	body := `{"amount_ulxc":1000000,"pad":"` + strings.Repeat("x", 2<<20) + `"}`
	if code, out := b5065Post(r, ws, "/v1/workspaces/"+ws+"/agents/"+payer+"/fund", body); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("a 2 MB body on fund = %d %s, want 413", code, out)
	}
	if after := b5065Rows(t, pool, ws); after != before {
		t.Fatalf("the refused fund wrote %d ledger rows", after-before)
	}
}
