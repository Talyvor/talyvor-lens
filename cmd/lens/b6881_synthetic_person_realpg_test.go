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
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/devicekey"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/storedanswers"
	"github.com/talyvor/lens/internal/workspace"
)

// B68.81 — a nightly tester asked to be a person on POST /v1/synthetic/workspaces is paid by an accepted contact's chat
// id as a person who signed up with the phone is: one entry of two postings, one on each side, and one person_payments
// row. A tester not asked to be a person still finds nobody, with nothing posted, and a real workspace is never made a
// person this way.
func TestB6881_ASyntheticTesterAskedToBeAPersonIsPaidAsOne(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	wsm := workspace.New(pool)
	synthetic := chi.NewRouter()
	mountSyntheticRoutes(synthetic, "the-key", syntheticDeps{workspaces: wsm, credits: economy.NewDualTokenStore(nil, pool, nil),
		answers: storedanswers.New(pool, nil), audit: pool,
		mint: func(workspaceID, _ string, _ []string, _ time.Duration) (string, error) {
			return "tok-" + workspaceID, nil
		}})
	testers := func(body string) []string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/synthetic/workspaces", strings.NewReader(body))
		req.Header.Set(syntheticKeyHeader, "the-key")
		w := httptest.NewRecorder()
		synthetic.ServeHTTP(w, req)
		var out struct {
			Workspaces []syntheticUser `json:"workspaces"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); w.Code != http.StatusCreated || err != nil {
			t.Fatalf("create %s = %d %s", body, w.Code, w.Body.String())
		}
		var ids []string
		for _, u := range out.Workspaces {
			ids = append(ids, u.WorkspaceID)
		}
		return ids
	}
	sender := testers(`{"count":1}`)[0]
	grace := testers(`{"count":1,"account_type":"personal","person":true}`)[0]
	alan := testers(`{"count":1,"account_type":"personal"}`)[0]

	confirmedAccounts(t, pool, sender)
	b := newB468Payer(t, pool, sender, "EUR", economy.OutsidePayee{Name: "Grace Hopper", Country: "DE", IBAN: "DE89370400440532013000", BIC: "COBADEFFXXX"},
		func(store *economy.DualTokenStore, r *partners.Registry) *money.Registry {
			return sandboxMoneyLayer(t, pool, store, r)
		})
	store := b.store
	store.SetPersonLookupsPerHour(1000)
	verified := func(w, name string) {
		exec(`INSERT INTO workspace_verifications (workspace_id, level, subject, method, status, evidence_ref, verified_name)
			VALUES ($1, 2, 'person', 'test', 'completed', $2, $3)`, w, "ev-"+w, name)
	}
	verified(sender, "Ada Lovelace")
	var companyEUR, partnerEUR string
	if err := pool.QueryRow(ctx, `SELECT (SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'company' AND currency = 'EUR'),
		(SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'partner' AND currency = 'EUR')`, sender).Scan(&companyEUR, &partnerEUR); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PostMoney(ctx, economy.MoneyEntry{WorkspaceID: sender, Capability: economy.CapabilityPaymentsIn, Kind: "test_top_up",
		IdempotencyKey: "company-top-up", Funding: economy.FundingTest, Counterparty: "Test payer", Postings: []economy.MoneyPosting{
			{AccountID: partnerEUR, AmountMinor: -20_000}, {AccountID: companyEUR, AmountMinor: 20_000}}}); err != nil {
		t.Fatal(err)
	}
	chatProfile := func(id, user string) {
		exec(`INSERT INTO chat_profiles (id, user_id, workspace_id, handle, handle_key, name) VALUES ($1, $2, $2, $1, $1, $1)`, id, user)
	}
	chatProfile("cp_b6881_ada", sender)
	// Both testers passed their identity check, hold a euro account, and are the sender's accepted contacts.
	eur := map[string]string{}
	for w, name := range map[string]string{grace: "Grace Brewster Hopper", alan: "Alan Turing"} {
		verified(w, name)
		confirmedAccounts(t, pool, w)
		a, err := store.OpenCurrencyAccount(ctx, w, "", "EUR", "test")
		if err != nil {
			t.Fatal(err)
		}
		eur[w] = a.ID
		chatProfile("cp_b6881_"+strings.ToLower(strings.Fields(name)[0]), w)
		exec(`INSERT INTO chat_contacts (asker_id, asked_id, workspace_id, status, answered_at) VALUES ($1, $2, $1, 'accepted', now())`, sender, w)
	}

	r := chi.NewRouter()
	mountPersonPaymentRoutes(r, store)
	owner := &auth.AuthContext{WorkspaceID: sender, AuthMethod: auth.MethodJWT, UserID: sender, Scopes: []string{auth.ScopeKeys}}
	call := func(path string, body any) (int, map[string]any, string) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
		req = req.WithContext(auth.WithAuthContext(req.Context(), owner))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out, w.Body.String()
	}
	phone, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&phone.PublicKey)
	exec(`UPDATE workspace_device_keys SET public_key = $2 WHERE id = $1`, "dev_"+sender, spki)
	signed := func(key, to string) map[string]any {
		t.Helper()
		p := map[string]any{"to": to, "amount_minor": 2_500, "currency": "EUR", "note": "Lunch", "idempotency_key": key}
		code, ch, _ := call("/v1/money/people/pay/challenge", p)
		challenge, _ := ch["challenge"].(string)
		if code != http.StatusOK || challenge == "" {
			t.Fatalf("the challenge = %d %v", code, ch)
		}
		h := sha256.Sum256(devicekey.Message(challenge))
		sig, _ := ecdsa.SignASN1(rand.Reader, phone, h[:])
		p["assertion"] = map[string]string{"device_id": "dev_" + sender, "challenge": challenge, "signature": base64.RawURLEncoding.EncodeToString(sig)}
		return p
	}
	ledger := func() string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT e.id, p.account_id, p.amount_minor FROM money_entries e
			JOIN money_postings p ON p.entry_id = e.id WHERE e.kind = 'person_payment' ORDER BY e.created_at, p.line`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id, acct string
			var amount int64
			_ = rows.Scan(&id, &acct, &amount)
			out = append(out, id+" "+acct+" "+jsonOf(amount))
		}
		return strings.Join(out, "; ")
	}

	// The tester asked to be a person is paid by their chat id.
	code, paid, body := call("/v1/money/people/pay", signed("b1", "cp_b6881_grace"))
	if code != http.StatusCreated || paid["to_shown_name"] != "Grace H." {
		t.Fatalf("pay the synthetic person by their chat id = %d %s, want 201 to Grace H.", code, body)
	}
	id, _ := paid["id"].(string)
	want := id + " " + companyEUR + " -2500; " + id + " " + eur[grace] + " 2500"
	if got := ledger(); got != want {
		t.Fatalf("the ledger = %q, want one entry of two postings %q", got, want)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM person_payments WHERE id = $1 AND from_workspace_id = $2 AND to_workspace_id = $3
		AND to_account_id = $4 AND amount_minor = 2500`, id, sender, grace, eur[grace]).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("person_payments rows for the payment = %d (%v), want 1", rows, err)
	}

	// The tester not asked to be a person is nobody, and nothing is posted.
	_, _, nobody := call("/v1/money/people/find", map[string]any{"to": "nobody.here"})
	if code, _, body := call("/v1/money/people/pay", signed("b2", "cp_b6881_alan")); code != http.StatusNotFound || body != nobody {
		t.Errorf("pay the tester not asked to be a person = %d %s, want exactly as nobody: %s", code, body, nobody)
	}
	if got := ledger(); got != want {
		t.Fatalf("the refused payment posted: ledger %q, want %q", got, want)
	}

	// A real workspace is never made a person here.
	exec(`INSERT INTO workspaces (id, name, cache_prefix, active) VALUES ('u-b6881-real', 'A real person', 'u-b6881-real', true)`)
	if err := wsm.MakeSyntheticPerson(ctx, "u-b6881-real"); !errors.Is(err, workspace.ErrNotSyntheticPerson) {
		t.Errorf("make a real workspace a person = %v, want ErrNotSyntheticPerson", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM people WHERE identity = $1`, workspace.SyntheticPersonIdentity("u-b6881-real")).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("people rows for the real workspace = %d (%v), want 0", rows, err)
	}
}
