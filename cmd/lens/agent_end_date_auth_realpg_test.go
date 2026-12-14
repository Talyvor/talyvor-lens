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
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/devicekey"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/money/holdings"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/screening"
	"github.com/talyvor/lens/internal/tenant"
)

// B28.311 — only the agent's own owner sets its end date. Mounted behind workspaceIsolationMiddleware as main.go
// mounts it: B's owner is refused A's path and finds no such agent through B's own, the agent's own key is refused,
// and A's agent keeps its date. A first date, or an earlier one, applies at once; clearing it or moving it later
// loosens control as resuming does, so once the workspace has a key it takes the owner's signature over a challenge
// naming exactly that date.
func TestAgentEndDate_OnlyItsOwnerSetsItAndLoosensItSigned(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const wsA, wsB = "ws-end-date-auth-a", "ws-end-date-auth-b"
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetDeviceKeys(devicekey.Verifier{AllowTest: true})
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(workspaceIsolationMiddleware)
		mountDeviceKeyRoutes(authed, store)
		mountAgentAccountRoutes(authed, store, tenant.NewStore(pool))
	})
	a, err := store.CreateAgent(ctx, wsA, "contractor", "user-ada")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, wsA, a.ID, "key-end-date-auth"); err != nil {
		t.Fatal(err)
	}
	ownerA := &auth.AuthContext{WorkspaceID: wsA, AuthMethod: auth.MethodJWT, UserID: "user-ada", Scopes: []string{auth.ScopeKeys}}
	ownerB := &auth.AuthContext{WorkspaceID: wsB, AuthMethod: auth.MethodJWT, UserID: "user-bea", Scopes: []string{auth.ScopeKeys}}
	agentKey := &auth.AuthContext{WorkspaceID: wsA, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-end-date-auth"}
	call := func(who *auth.AuthContext, method, path, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	endsAt := func() *time.Time {
		t.Helper()
		var at *time.Time
		if err := pool.QueryRow(ctx, `SELECT ends_at FROM agent_accounts WHERE id = $1`, a.ID).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	date := func(at time.Time) string { return `"` + at.UTC().Format(time.RFC3339) + `"` }
	onA := "/v1/workspaces/" + wsA + "/agents/" + a.ID
	onB := "/v1/workspaces/" + wsB + "/agents/" + a.ID
	day := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	if code, out := call(ownerA, http.MethodPatch, onA, `{"ends_at":`+date(day)+`}`); code != http.StatusOK {
		t.Fatalf("the owner's first end date = %d %v, want 200 at once", code, out)
	}
	for _, body := range []string{`{"ends_at":null}`, `{"ends_at":` + date(day.Add(time.Hour)) + `}`, `{"ends_at":` + date(day.Add(-time.Hour)) + `}`} {
		if code, out := call(ownerB, http.MethodPatch, onA, body); code != http.StatusForbidden {
			t.Fatalf("B's owner, signed in to B, PATCH A's agent %s = %d %v, want 403", body, code, out)
		}
		if code, out := call(ownerB, http.MethodPatch, onB, body); code != http.StatusNotFound {
			t.Fatalf("B's owner PATCH A's agent through B's path %s = %d %v, want 404", body, code, out)
		}
		if code, out := call(agentKey, http.MethodPatch, onA, body); code != http.StatusForbidden {
			t.Fatalf("the agent's own key PATCH its end date %s = %d %v, want 403", body, code, out)
		}
		if got := endsAt(); got == nil || !got.Equal(day) {
			t.Fatalf("after %s from B and the agent's key, A's ends_at = %v, want %s unchanged", body, got, day)
		}
	}

	// The owner's phone holds a device key from here on.
	b64 := base64.RawURLEncoding.EncodeToString
	phone, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&phone.PublicKey)
	sign := func(challenge string) string {
		h := sha256.Sum256(devicekey.Message(challenge))
		sig, _ := ecdsa.SignASN1(rand.Reader, phone, h[:])
		return b64(sig)
	}
	_, ch := call(ownerA, http.MethodPost, "/v1/money/devices/challenge", "")
	regChallenge, _ := ch["challenge"].(string)
	code, dev := call(ownerA, http.MethodPost, "/v1/money/devices", jsonOf(map[string]string{"platform": "test", "name": "Ada's phone",
		"public_key": b64(spki), "challenge": regChallenge, "signature": sign(regChallenge), "attestation": ""}))
	if code != http.StatusCreated {
		t.Fatalf("register device = %d %v", code, dev)
	}
	signed := func(over, set string) string {
		t.Helper()
		code, c := call(ownerA, http.MethodPost, onA+"/end-date/challenge", `{"ends_at":`+over+`}`)
		if code != http.StatusOK {
			t.Fatalf("end-date challenge for %s = %d %v", over, code, c)
		}
		challenge := c["challenge"].(string)
		return `{"ends_at":` + set + `,"assertion":` + jsonOf(map[string]string{"device_id": dev["id"].(string), "challenge": challenge, "signature": sign(challenge)}) + `}`
	}

	// Earlier applies at once; later or cleared, unsigned or signed over another date, is refused and leaves it.
	earlier := day.Add(-time.Hour)
	if code, out := call(ownerA, http.MethodPatch, onA, `{"ends_at":`+date(earlier)+`}`); code != http.StatusOK || !endsAt().Equal(earlier) {
		t.Fatalf("an earlier end date = %d %v, want 200 at once", code, out)
	}
	later := day.Add(time.Hour)
	for name, body := range map[string]string{
		"later, unsigned":                   `{"ends_at":` + date(later) + `}`,
		"cleared, unsigned":                 `{"ends_at":null}`,
		"later, signed over another date":   signed(date(later.Add(time.Hour)), date(later)),
		"cleared, signed over a later date": signed(date(later), `null`),
	} {
		if code, out := call(ownerA, http.MethodPatch, onA, body); code != http.StatusForbidden || !endsAt().Equal(earlier) {
			t.Fatalf("%s = %d %v, ends_at %v; want 403 and %s kept", name, code, out, endsAt(), earlier)
		}
	}
	if code, out := call(ownerA, http.MethodPatch, onA, signed(date(later), date(later))); code != http.StatusOK || !endsAt().Equal(later) {
		t.Fatalf("later, signed = %d %v, ends_at %v; want 200 and %s", code, out, endsAt(), later)
	}
	if code, out := call(ownerA, http.MethodPatch, onA, signed(`null`, `null`)); code != http.StatusOK || endsAt() != nil {
		t.Fatalf("cleared, signed = %d %v, ends_at %v; want 200 and none", code, out, endsAt())
	}
}

// B28.311 — at its end date the sweep empties what archiving needs empty, each in one entry: the agent's currency
// account goes back to the company's in one agent_funding_back entry. What cannot move without its owner — the
// crypto wallet, which only the person's passkey sweeps — is left where it is, the agent is refused, and the owner
// sees it listed on the agent as left at its end. A second pass moves nothing.
func TestAgentEndDate_SweepsItsCurrencyAccountAndShowsTheWalletLeft(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-end-date-accounts"
	confirmedAccounts(t, pool, ws)
	store := economy.NewDualTokenStore(nil, pool, nil)
	store.SetAccountPartners(partners.NewRegistry(nil))
	store.SetScreener(screening.NewScreener(pool, partners.NewRegistry(nil)))
	company, err := store.OpenCurrencyAccount(ctx, ws, "", "GBP", "test")
	if err != nil {
		t.Fatal(err)
	}
	a, err := store.CreateAgent(ctx, ws, "contractor", "owner")
	if err != nil {
		t.Fatal(err)
	}
	gbp, err := store.OpenCurrencyAccount(ctx, ws, a.ID, "GBP", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddTestMoney(ctx, ws, company.ID, 100_00, "end-date-in"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MoveAgentMoney(ctx, ws, gbp.ID, economy.ToAgent, 25_10, "test", "end-date-fund", "owner"); err != nil {
		t.Fatal(err)
	}
	const evm = "0x00000000000000000000000000000000000B2831"
	if _, err := pool.Exec(ctx, `INSERT INTO agent_smart_accounts (agent_id, workspace_id, address, factory, implementation,
		owner_credential_id, owner_public_key, agent_signer, provider, solana_address) VALUES ($1, $2, $3, '0x0', '0x0', 'cred', $4, '0x0', 'coinbase', '')`,
		a.ID, ws, evm, make([]byte, 64)); err != nil {
		t.Fatal(err)
	}
	store.SetCryptoHoldings(map[string]holdings.Reader{
		"base": heldBy{evm: {{Address: "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913", Symbol: "USDC", Decimals: 6, Amount: big.NewInt(25_000000)}}},
	}, holdings.Verified(), holdings.TestPrices{})
	if _, err := pool.Exec(ctx, `UPDATE agent_accounts SET ends_at = now() - interval '1 second' WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}

	type posting struct {
		account string
		amount  int64
	}
	backs := func() []posting {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT p.account_id, p.amount_minor FROM money_postings p JOIN money_entries e ON e.id = p.entry_id
			WHERE e.workspace_id = $1 AND e.kind = 'agent_funding_back' ORDER BY p.amount_minor`, ws)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ps []posting
		for rows.Next() {
			var p posting
			if err := rows.Scan(&p.account, &p.amount); err != nil {
				t.Fatal(err)
			}
			ps = append(ps, p)
		}
		return ps
	}
	if _, err := store.EndAgentsDue(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, want := backs(), []posting{{gbp.ID, -25_10}, {company.ID, 25_10}}; len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("agent_funding_back postings %v, want %v: one entry of the agent's whole £25.10", got, want)
	}
	var left int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(sum(balance_minor), 0)::bigint FROM money_account_balances WHERE account_id = $1`, gbp.ID).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("the agent's GBP account holds %d after its end date, want 0", left)
	}
	if again, err := store.EndAgentsDue(ctx, time.Now()); err != nil || len(again) != 0 || len(backs()) != 2 {
		t.Fatalf("a second pass = %v, %v, %d postings; want nothing moved", again, err, len(backs()))
	}

	r := chi.NewRouter()
	mountAgentAccountRoutes(r, store, tenant.NewStore(pool))
	req := httptest.NewRequest(http.MethodGet, "/v1/workspaces/"+ws+"/agents", nil)
	req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "owner", Scopes: []string{auth.ScopeKeys}}))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var book struct {
		Agents []struct {
			ID      string `json:"id"`
			EndedAt *time.Time
			EndLeft []struct {
				What    string `json:"what"`
				Network string `json:"network"`
			} `json:"end_left"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &book); err != nil || len(book.Agents) != 1 {
		t.Fatalf("book = %d %s", w.Code, w.Body.String())
	}
	if got := book.Agents[0].EndLeft; len(got) != 1 || got[0].What != "crypto_wallet" || got[0].Network != "base" {
		t.Fatalf("left at its end = %+v in %s, want the crypto wallet on base", got, w.Body.String())
	}
}
