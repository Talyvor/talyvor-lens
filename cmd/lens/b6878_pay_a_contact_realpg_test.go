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
	"github.com/talyvor/lens/internal/workspace"
)

// B68.78 — the phone's Send in a person's chat pays them by their chat id (cp_…, B68.23), through the real routes on a
// migrated schema. The owner's payment to an accepted contact, signed over the challenge for exactly that payment, arrives
// in the contact's account as their name would pay them: one entry of two postings that sum to zero. A chat id of
// someone who is not the account's contact, of a contact either side blocked, and an agent's payment to a contact answer
// as nobody, with nothing posted. Each side's statement line names the other by their chat id while they are contacts,
// and stops once one blocks the other.
func TestB6878_PayAChatContactByTheirChatID(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws = "ws-b6878-sender"
	confirmedAccounts(t, pool, ws)
	b := newB468Payer(t, pool, ws, "EUR", economy.OutsidePayee{Name: "Grace Hopper", Country: "DE", IBAN: "DE89370400440532013000", BIC: "COBADEFFXXX"},
		func(store *economy.DualTokenStore, r *partners.Registry) *money.Registry {
			return sandboxMoneyLayer(t, pool, store, r)
		})
	store, agent := b.store, b.acct.AgentID
	store.SetPersonLookupsPerHour(1000)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	verified := func(w, name string) {
		exec(`INSERT INTO workspace_verifications (workspace_id, level, subject, method, status, evidence_ref, verified_name)
			VALUES ($1, 2, 'person', 'test', 'completed', $2, $3)`, w, "ev-"+w, name)
	}
	verified(ws, "Ada Lovelace")
	var companyEUR, partnerEUR string
	if err := pool.QueryRow(ctx, `SELECT (SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'company' AND currency = 'EUR'),
		(SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'partner' AND currency = 'EUR')`, ws).Scan(&companyEUR, &partnerEUR); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PostMoney(ctx, economy.MoneyEntry{WorkspaceID: ws, Capability: economy.CapabilityPaymentsIn, Kind: "test_top_up",
		IdempotencyKey: "company-top-up", Funding: economy.FundingTest, Counterparty: "Test payer", Postings: []economy.MoneyPosting{
			{AccountID: partnerEUR, AmountMinor: -20_000}, {AccountID: companyEUR, AmountMinor: 20_000}}}); err != nil {
		t.Fatal(err)
	}
	chatProfile := func(id, user, handle string) {
		exec(`INSERT INTO chat_profiles (id, user_id, workspace_id, handle, handle_key, name) VALUES ($1, $2, $2, $3, $3, $3)`, id, user, handle)
	}
	chatProfile("cp_b6878_ada", ws, "ada.b6878")
	// A person with a euro account who never said yes to being found by name, number or email, and their chat id.
	person := func(id, phone, fullName string) (wsID, eur string) {
		t.Helper()
		identity := "test|" + id
		wsID = workspace.FirstAccountID(identity)
		exec(`INSERT INTO people (id, phone, identity, phone_sandbox, phone_confirmed_at) VALUES ($1, $2, $3, true, now())`, id, phone, identity)
		exec(`INSERT INTO workspaces (id, name, cache_prefix, account_type, money_kind) VALUES ($1, $2, $1, 'personal', 'hybrid')`, wsID, fullName)
		verified(wsID, fullName)
		confirmedAccounts(t, pool, wsID)
		a, err := store.OpenCurrencyAccount(ctx, wsID, "", "EUR", "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SetPersonFinding(ctx, id, economy.PersonFindingChange{}); err != nil {
			t.Fatal(err)
		}
		chatProfile("cp_b6878_"+id, wsID, id+".b6878")
		return wsID, a.ID
	}
	graceWS, graceEUR := person("grace", "+447700900123", "Grace Brewster Hopper")
	person("alan", "+447700900456", "Alan Turing")
	kenWS, _ := person("ken", "+447700900789", "Ken Thompson")
	accept := func(a, b string) {
		exec(`INSERT INTO chat_contacts (asker_id, asked_id, workspace_id, status, answered_at) VALUES ($1, $2, $1, 'accepted', now())`, a, b)
	}
	accept(ws, graceWS)
	accept(kenWS, ws)
	exec(`INSERT INTO chat_blocks (blocker_id, blocked_id, workspace_id) VALUES ($1, $2, $1)`, kenWS, ws) // Ken blocked Ada

	r := chi.NewRouter()
	mountPersonPaymentRoutes(r, store)
	call := func(who *auth.AuthContext, path string, body any) (int, map[string]any, string) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out, w.Body.String()
	}
	owner := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: ws, Scopes: []string{auth.ScopeKeys}}
	phone, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&phone.PublicKey)
	exec(`UPDATE workspace_device_keys SET public_key = $2 WHERE id = $1`, "dev_"+ws, spki)
	payment := func(key, to string, minor int64) map[string]any {
		return map[string]any{"to": to, "amount_minor": minor, "currency": "EUR", "note": "Lunch", "idempotency_key": key}
	}
	signed := func(p map[string]any) map[string]any {
		t.Helper()
		code, ch, _ := call(owner, "/v1/money/people/pay/challenge", p)
		challenge, _ := ch["challenge"].(string)
		if code != http.StatusOK || challenge == "" {
			t.Fatalf("the challenge = %d %v", code, ch)
		}
		h := sha256.Sum256(devicekey.Message(challenge))
		sig, _ := ecdsa.SignASN1(rand.Reader, phone, h[:])
		out := map[string]any{"assertion": map[string]string{"device_id": "dev_" + ws, "challenge": challenge,
			"signature": base64.RawURLEncoding.EncodeToString(sig)}}
		for k, v := range p {
			out[k] = v
		}
		return out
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

	// A contact's chat id pays them, signed over the challenge for exactly this payment.
	code, paid, body := call(owner, "/v1/money/people/pay", signed(payment("c1", "cp_b6878_grace", 2_500)))
	if code != http.StatusCreated || paid["to_shown_name"] != "Grace H." {
		t.Fatalf("pay Grace by her chat id = %d %s, want 201 to Grace H.", code, body)
	}
	id, _ := paid["id"].(string)
	want := id + " " + companyEUR + " -2500; " + id + " " + graceEUR + " 2500"
	if got := ledger(); got != want {
		t.Fatalf("the ledger = %q, want one entry of two postings %q", got, want)
	}
	for acct, w := range map[string]struct {
		ws    string
		minor int64
	}{companyEUR: {ws, 17_500}, graceEUR: {graceWS, 2_500}} {
		if got, err := store.Balance(ctx, w.ws, acct); err != nil || got.TestMinor != w.minor {
			t.Fatalf("%s holds %+v (%v), want %d", acct, got, err, w.minor)
		}
	}

	// Anyone else's chat id is nobody, and nothing is posted: an admin's role session on the account has no contacts.
	_, _, nobody := call(owner, "/v1/money/people/find", map[string]any{"to": "nobody.here"})
	agentKey := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-agent", Scopes: []string{auth.ScopeProxy}}
	admin := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "pkey-b6878-admin", Role: "admin", Scopes: []string{auth.ScopeKeys}}
	if err := store.AttachAgentKey(ctx, ws, agent, "key-agent"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		who  *auth.AuthContext
		what string
		body map[string]any
	}{
		{owner, "not a contact", signed(payment("c2", "cp_b6878_alan", 1_000))},
		{owner, "a contact who blocked the account", signed(payment("c3", "cp_b6878_ken", 1_000))},
		{owner, "no one's chat id", signed(payment("c4", "cp_b6878_nobody", 1_000))},
		{owner, "the account's own chat id", signed(payment("c5", "cp_b6878_ada", 1_000))},
		{agentKey, "an agent paying a contact", payment("c6", "cp_b6878_grace", 1_000)},
		{admin, "an admin's role session paying the owner's contact", signed(payment("c7", "cp_b6878_grace", 1_000))},
	} {
		if code, _, body := call(c.who, "/v1/money/people/pay", c.body); code != http.StatusNotFound || body != nobody {
			t.Errorf("pay %s = %d %s, want exactly as nobody: %s", c.what, code, body, nobody)
		}
	}
	if got := ledger(); got != want {
		t.Fatalf("the refused payments posted: ledger %q, want %q", got, want)
	}
	cpName := "cp_grace"
	if _, err := store.SetPersonFinding(ctx, "grace", economy.PersonFindingChange{Name: &cpName}); !errors.Is(err, economy.ErrPersonName) {
		t.Errorf("Grace claims the Talyvor name cp_grace = %v, want refused: a chat id starts so", err)
	}

	// Each side's statement names the other by their chat id while they are contacts.
	line := func(w, acct string) economy.MoneyStatementLine {
		t.Helper()
		st, err := store.AccountStatement(economy.WithChatUser(ctx, w), w, "", acct, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
		if err != nil || len(st.Lines) == 0 {
			t.Fatalf("%s's statement: %v %+v", acct, err, st)
		}
		return st.Lines[len(st.Lines)-1]
	}
	for _, s := range []struct{ ws, acct, other string }{{ws, companyEUR, "cp_b6878_grace"}, {graceWS, graceEUR, "cp_b6878_ada"}} {
		l := line(s.ws, s.acct)
		raw, _ := json.Marshal(l)
		if l.EntryID != id || !strings.Contains(string(raw), `"counterparty_person":"`+s.other+`"`) {
			t.Errorf("%s's statement line = %s, want the payment naming %s", s.ws, raw, s.other)
		}
	}
	exec(`INSERT INTO chat_blocks (blocker_id, blocked_id, workspace_id) VALUES ($1, $2, $1)`, graceWS, ws)
	if l := line(ws, companyEUR); l.CounterpartyPerson != "" {
		t.Errorf("after Grace blocked the account its statement still names her: %+v", l)
	}
}
