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

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/devicekey"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/rooms"
	"github.com/talyvor/lens/internal/tenant"
	"github.com/talyvor/lens/internal/workspace"
)

// B68.41 — a group's pot on its Room's wallet, through Lens's routes on a migrated schema. A member's add is today's
// payment to a person, signed over the same challenge with the same key, paid to the pot's owner into the room's
// wallet: one entry of two postings, one person_payments row and one share tied to its payer. Unsigned, or signed for
// another amount, it moves nothing; a retry under the same key adds once. Everyone in the room reads who added what and
// never a balance. A member without may_spend pays nothing from the pot, and a member with it pays under the wallet's
// rules (a new payee waits for the owner). The owner's return pays each payer back their share of what is left, rounded
// down, and creates no money: the rounding stays in the wallet. Another workspace is 404 and an agent's own key 403. A
// group chat's admin opens a pot for a chat without a room, which opens a private room holding the chat's people.
func TestB6841_AGroupsPotOnItsRoomsWallet(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const owner, ann, bob, cy, stranger = "ws-b6841-owner", "ws-b6841-ann", "ws-b6841-bob", "ws-b6841-cy", "ws-b6841-stranger"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	names := map[string]string{owner: "Olu Owner", ann: "Ann Adder", bob: "Bob Builder", cy: "Cy Member", stranger: "Sam Stranger"}
	for ws, name := range names {
		exec(`INSERT INTO workspaces (id, name, cache_prefix, account_type, money_kind) VALUES ($1, $2, $1, 'personal', 'hybrid')`, ws, name)
		confirmedAccounts(t, pool, ws)
		exec(`INSERT INTO workspace_verifications (workspace_id, level, subject, method, status, evidence_ref, verified_name)
			VALUES ($1, 2, 'person', 'test', 'completed', $2, $3)`, ws, "ev-"+ws, name)
	}
	b := newB468Payer(t, pool, owner, "EUR", economy.OutsidePayee{Name: "Grace Hopper", Country: "DE", IBAN: "DE89370400440532013000", BIC: "COBADEFFXXX"},
		func(store *economy.DualTokenStore, r *partners.Registry) *money.Registry {
			return sandboxMoneyLayer(t, pool, store, r)
		})
	store := b.store
	store.SetPersonLookupsPerHour(1000)

	// Each payer: a euro account holding €200, and a phone key that signs.
	keys := map[string]*ecdsa.PrivateKey{}
	eur := map[string]string{}
	for _, ws := range []string{ann, bob, cy, stranger} {
		a, err := store.OpenCurrencyAccount(ctx, ws, "", "EUR", "test")
		if err != nil {
			t.Fatal(err)
		}
		eur[ws] = a.ID
		var partner string
		if err := pool.QueryRow(ctx, `SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'partner' AND currency = 'EUR'`, ws).Scan(&partner); err != nil {
			t.Fatal(err)
		}
		if _, err := store.PostMoney(ctx, economy.MoneyEntry{WorkspaceID: ws, Capability: economy.CapabilityPaymentsIn, Kind: "test_top_up",
			IdempotencyKey: "top-up-" + ws, Funding: economy.FundingTest, Counterparty: "Test payer", Postings: []economy.MoneyPosting{
				{AccountID: partner, AmountMinor: -20_000}, {AccountID: a.ID, AmountMinor: 20_000}}}); err != nil {
			t.Fatal(err)
		}
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		spki, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
		exec(`INSERT INTO workspace_device_keys (id, workspace_id, platform, public_key, attestation, push_token) VALUES ($1, $2, 'test', $3, '\x00', 'tok')`,
			"dev_"+ws, ws, spki)
		keys[ws] = k
	}

	// The owner's room — private rooms come with a team plan — its wallet, and its people: Bob may spend, Cy may not,
	// the stranger is in no room.
	exec(`INSERT INTO subscriptions (workspace_id, stripe_subscription_id, stripe_customer_id, price_id, status, livemode, last_event_at,
		plan, byok) VALUES ($1, 'sub_b6841', 'cus_b6841', 'price_team', 'active', false, NOW(), 'team', false)`, owner)
	roomStore := rooms.NewStore(pool, 3000)
	roomStore.SetKeys(tenant.NewStore(pool))
	store.SetRoomBudgets(roomStore)
	room, err := roomStore.Create(ctx, owner, owner, rooms.Draft{Title: "Lisbon trip", Visibility: rooms.Private,
		Terms: rooms.TermsDraft{SpendPolicy: rooms.SpendMembersWithSpend}})
	if err != nil {
		t.Fatal(err)
	}
	if room.Wallet == nil {
		t.Fatal("the room opened without its wallet")
	}
	wallet := room.Wallet.AgentID
	for ws, spend := range map[string]bool{ann: false, bob: true, cy: false} {
		exec(`INSERT INTO room_members (room_id, workspace_id, user_id, role, may_spend, terms_version) VALUES ($1, $2, $2, 'member', $3, 1)`,
			room.ID, ws, spend)
	}

	r := chi.NewRouter()
	mountRoomPotRoutes(r, roomStore, store)
	mountPersonPaymentRoutes(r, store)
	call := func(who *auth.AuthContext, method, path string, body any) (int, map[string]any, string) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out, w.Body.String()
	}
	person := func(ws string) *auth.AuthContext {
		return &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: ws, Scopes: []string{auth.ScopeKeys}}
	}
	pot := "/v1/rooms/" + room.ID + "/pot"
	add := func(key string, minor int64) map[string]any {
		return map[string]any{"amount_minor": minor, "note": "Flights", "idempotency_key": key}
	}
	// signed signs body with ws's phone key over the challenge the challenge route issues for asked.
	signed := func(ws, challengePath string, asked, body map[string]any) map[string]any {
		t.Helper()
		code, ch, raw := call(person(ws), http.MethodPost, challengePath, asked)
		challenge, _ := ch["challenge"].(string)
		if code != http.StatusOK || challenge == "" {
			t.Fatalf("%s's challenge = %d %s", ws, code, raw)
		}
		h := sha256.Sum256(devicekey.Message(challenge))
		sig, _ := ecdsa.SignASN1(rand.Reader, keys[ws], h[:])
		out := map[string]any{"assertion": map[string]string{"device_id": "dev_" + ws, "challenge": challenge,
			"signature": base64.RawURLEncoding.EncodeToString(sig)}}
		for k, v := range body {
			out[k] = v
		}
		return out
	}
	addSigned := func(ws string, body map[string]any) map[string]any {
		return signed(ws, pot+"/add/challenge", body, body)
	}
	ledger := func() string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT e.kind, p.account_id, p.amount_minor FROM money_entries e JOIN money_postings p ON p.entry_id = e.id
			WHERE e.kind IN ('person_payment', 'pot_return') ORDER BY e.created_at, e.id, p.line`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var kind, acct string
			var amount int64
			_ = rows.Scan(&kind, &acct, &amount)
			out = append(out, kind+" "+acct+" "+jsonOf(amount))
		}
		return strings.Join(out, "; ")
	}
	count := func(table string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	balance := func(ws, acct string) int64 {
		t.Helper()
		got, err := store.Balance(ctx, ws, acct)
		if err != nil {
			t.Fatal(err)
		}
		return got.TestMinor
	}

	// Only the room's owner opens its pot; anyone not in the room is not told it exists.
	draft := map[string]any{"currency": "EUR", "goal_minor": 60_000, "split": "equal"}
	if code, _, body := call(person(ann), http.MethodPost, pot, draft); code != http.StatusForbidden {
		t.Fatalf("a member opens the pot = %d %s, want 403", code, body)
	}
	if code, _, body := call(person(stranger), http.MethodPost, pot, draft); code != http.StatusNotFound {
		t.Fatalf("another workspace opens the pot = %d %s, want 404", code, body)
	}
	code, opened, body := call(person(owner), http.MethodPost, pot, draft)
	if code != http.StatusCreated || opened["currency"] != "EUR" || opened["split_line"] != "Split equally between 4" {
		t.Fatalf("the owner opens the pot = %d %s, want 201 in EUR split equally between 4", code, body)
	}
	if code, _, body := call(person(owner), http.MethodPost, pot, draft); code != http.StatusConflict {
		t.Fatalf("a second pot = %d %s, want 409", code, body)
	}
	var walletEUR string
	if err := pool.QueryRow(ctx, `SELECT id FROM money_accounts WHERE workspace_id = $1 AND agent_id = $2 AND currency = 'EUR'`, owner, wallet).
		Scan(&walletEUR); err != nil {
		t.Fatalf("the room's wallet has no euro account for the pot: %v", err)
	}

	// An add unsigned, or signed over another amount, moves nothing.
	if code, _, body := call(person(ann), http.MethodPost, pot+"/add", add("a1", 3_000)); code != http.StatusForbidden {
		t.Fatalf("an unsigned add = %d %s, want 403 as an unsigned payment to a person", code, body)
	}
	other := signed(ann, pot+"/add/challenge", add("a1", 1), add("a1", 3_000))
	if code, _, body := call(person(ann), http.MethodPost, pot+"/add", other); code != http.StatusForbidden {
		t.Fatalf("an add signed for another amount = %d %s, want 403", code, body)
	}
	if got := ledger(); got != "" {
		t.Fatalf("refused adds posted %q", got)
	}
	// Signed exactly as pay-a-person is: one entry of two postings, Ann's −€30 and the wallet's +€30, one payment row,
	// one share tied to Ann.
	a1 := addSigned(ann, add("a1", 3_000))
	code, paid, body := call(person(ann), http.MethodPost, pot+"/add", a1)
	payment, _ := paid["payment"].(map[string]any)
	if code != http.StatusCreated || payment["to_shown_name"] != "Olu O." || paid["split_line"] != "Split equally between 4" {
		t.Fatalf("Ann's add = %d %s, want 201 paid to Olu O. with the split line", code, body)
	}
	entry, _ := payment["id"].(string)
	want := "person_payment " + eur[ann] + " -3000; person_payment " + walletEUR + " 3000"
	if got := ledger(); got != want {
		t.Fatalf("the ledger = %q, want %q", got, want)
	}
	var shareEntry, sharePayer string
	var shareMinor int64
	if err := pool.QueryRow(ctx, `SELECT entry_id, payer_workspace_id, amount_minor FROM pot_shares WHERE kind = 'add'`).
		Scan(&shareEntry, &sharePayer, &shareMinor); err != nil || shareEntry != entry || sharePayer != ann || shareMinor != 3_000 {
		t.Fatalf("the share = %s %s %d (%v), want %s Ann's 3000", shareEntry, sharePayer, shareMinor, err, entry)
	}
	var ppTo string
	if err := pool.QueryRow(ctx, `SELECT to_account_id FROM person_payments WHERE id = $1`, entry).Scan(&ppTo); err != nil || ppTo != walletEUR {
		t.Fatalf("the payment row = %q (%v), want to the wallet's account", ppTo, err)
	}
	// The same add again adds once.
	if code, again, body := call(person(ann), http.MethodPost, pot+"/add", a1); code != http.StatusCreated ||
		again["payment"].(map[string]any)["id"] != entry {
		t.Fatalf("the retry = %d %s, want 201 with the same payment", code, body)
	}
	if got, n := ledger(), count("pot_shares"); got != want || n != 1 {
		t.Fatalf("the retry moved money or added a share: %q, %d shares", got, n)
	}

	// An agent's own key adds nothing; the owner funds the wallet, never adds a share; a stranger is not told of the pot.
	if err := store.AttachAgentKey(ctx, owner, b.acct.AgentID, "key-b6841-agent"); err != nil {
		t.Fatal(err)
	}
	agentKey := &auth.AuthContext{WorkspaceID: owner, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-b6841-agent", Scopes: []string{auth.ScopeProxy}}
	if code, _, body := call(agentKey, http.MethodPost, pot+"/add", add("k1", 100)); code != http.StatusForbidden {
		t.Fatalf("an agent's key adds = %d %s, want 403", code, body)
	}
	if code, _, body := call(agentKey, http.MethodPost, pot+"/pay", map[string]any{"to": "+447700900123", "amount_minor": 100, "idempotency_key": "k2"}); code != http.StatusForbidden {
		t.Fatalf("an agent's key pays from the pot = %d %s, want 403", code, body)
	}
	if code, _, body := call(person(stranger), http.MethodPost, pot+"/add/challenge", add("s1", 100)); code != http.StatusNotFound {
		t.Fatalf("another workspace adds = %d %s, want 404", code, body)
	}
	if code, _, body := call(person(stranger), http.MethodGet, pot, nil); code != http.StatusNotFound {
		t.Fatalf("another workspace reads the pot = %d %s, want 404", code, body)
	}

	// Bob adds €20 and Ann €10.01 more: shares of 4001 and 2000.
	for _, a := range []struct {
		ws, key string
		minor   int64
	}{{bob, "b1", 2_000}, {ann, "a2", 1_001}} {
		if code, _, body := call(person(a.ws), http.MethodPost, pot+"/add", addSigned(a.ws, add(a.key, a.minor))); code != http.StatusCreated {
			t.Fatalf("%s adds %d = %d %s", a.ws, a.minor, code, body)
		}
	}
	// Everyone in the room reads who added what, and never a balance; the owner alone reads what is no one's share.
	code, read, body := call(person(cy), http.MethodGet, pot, nil)
	shares, _ := read["shares"].([]any)
	held, _ := read["held"].(map[string]any)
	if code != http.StatusOK || len(shares) != 3 || held["test_minor"] != float64(6_001) || read["remainder"] != nil ||
		shares[0].(map[string]any)["payer"] != "Ann A." || shares[1].(map[string]any)["payer"] != "Bob B." {
		t.Fatalf("Cy reads the pot = %d %s, want three adds by name, 6001 held and no remainder", code, body)
	}
	for _, bal := range []string{"16999", "18000", "20000"} { // Ann's, Bob's and Cy's own accounts
		if strings.Contains(body, bal) {
			t.Fatalf("the pot shows a balance %s: %s", bal, body)
		}
	}

	// Paying from the pot is the wallet's: Cy, without may_spend, pays nothing.
	dana := "+447700900123"
	danaWS := workspace.FirstAccountID("test|dana")
	exec(`INSERT INTO people (id, phone, identity, phone_sandbox, phone_confirmed_at) VALUES ('dana', $1, 'test|dana', true, now())`, dana)
	exec(`INSERT INTO workspaces (id, name, cache_prefix, account_type, money_kind) VALUES ($1, 'Dana Scully', $1, 'personal', 'hybrid')`, danaWS)
	confirmedAccounts(t, pool, danaWS)
	exec(`INSERT INTO workspace_verifications (workspace_id, level, subject, method, status, evidence_ref, verified_name)
		VALUES ($1, 2, 'person', 'test', 'completed', 'ev-dana', 'Dana Scully')`, danaWS)
	if _, err := store.OpenCurrencyAccount(ctx, danaWS, "", "EUR", "test"); err != nil {
		t.Fatal(err)
	}
	byPhone := true
	if _, err := store.SetPersonFinding(ctx, "dana", economy.PersonFindingChange{ByPhone: &byPhone}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetAgentRules(ctx, owner, wallet, economy.AgentRules{MonthlyLimitULXC: 1_000_000_000, MaxPerRequestULXC: 200_000_000,
		ApprovalAboveULXC: 100_000_000}); err != nil {
		t.Fatal(err)
	}
	if code, _, body := call(person(cy), http.MethodPost, pot+"/pay", map[string]any{"to": dana, "amount_minor": 500, "idempotency_key": "c1"}); code != http.StatusForbidden {
		t.Fatalf("a member without may_spend pays from the pot = %d %s, want 403", code, body)
	}
	// Bob may spend it: his payment is the wallet's, under its rules, and a new payee waits for the owner's approval.
	if code, out, body := call(person(bob), http.MethodPost, pot+"/pay", map[string]any{"to": dana, "amount_minor": 500, "idempotency_key": "b2"}); code != http.StatusAccepted ||
		out["status"] != "pending_approval" {
		t.Fatalf("a member with may_spend pays a new payee from the pot = %d %s, want 202 waiting for the owner", code, body)
	}
	if got := ledger(); strings.Count(got, ";") != 5 {
		t.Fatalf("a refused or waiting pay from the pot posted: %q", got)
	}

	// The owner returns the pot: €60.01 held, Ann's share 4001 and Bob's 2000. Bob first spends €0.02 of it, so
	// 5999 is left: Ann floor(5999×4001/6001) = 3999, Bob floor(5999×2000/6001) = 1999, and 1 stays in the wallet.
	var walletPartner string
	if err := pool.QueryRow(ctx, `SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'partner' AND currency = 'EUR'`, owner).
		Scan(&walletPartner); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PostMoney(ctx, economy.MoneyEntry{WorkspaceID: owner, Capability: economy.CapabilityCurrencyAccounts, Kind: "test_spend",
		IdempotencyKey: "spend-b6841", Funding: economy.FundingTest, Counterparty: "Test shop", Postings: []economy.MoneyPosting{
			{AccountID: walletEUR, AmountMinor: -2}, {AccountID: walletPartner, AmountMinor: 2}}}); err != nil {
		t.Fatal(err)
	}
	if code, _, body := call(person(bob), http.MethodPost, pot+"/return", map[string]any{"idempotency_key": "r1"}); code != http.StatusForbidden {
		t.Fatalf("a member returns the pot = %d %s, want 403", code, body)
	}
	annBefore, bobBefore := balance(ann, eur[ann]), balance(bob, eur[bob])
	code, ret, body := call(person(owner), http.MethodPost, pot+"/return", map[string]any{"idempotency_key": "r1", "close": true})
	if code != http.StatusOK || len(ret["returned"].([]any)) != 2 || ret["remainder"].(map[string]any)["test_minor"] != float64(1) {
		t.Fatalf("the owner returns the pot = %d %s, want two payers paid back and 1 left", code, body)
	}
	if a, b, w := balance(ann, eur[ann])-annBefore, balance(bob, eur[bob])-bobBefore, balance(owner, walletEUR); a != 3_999 || b != 1_999 || w != 1 {
		t.Fatalf("paid back Ann %d and Bob %d, the wallet keeps %d; want 3999, 1999 and 1", a, b, w)
	}
	var sum int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(sum(p.amount_minor), 0)::bigint FROM money_entries e JOIN money_postings p ON p.entry_id = e.id
		WHERE e.kind = 'pot_return'`).Scan(&sum); err != nil || sum != 0 {
		t.Fatalf("the return's postings sum to %d (%v), want 0: it creates no money", sum, err)
	}
	// Again under the same key it answers the same return and pays nobody twice; the closed pot takes no more.
	if code, _, body := call(person(owner), http.MethodPost, pot+"/return", map[string]any{"idempotency_key": "r1"}); code != http.StatusOK ||
		balance(ann, eur[ann])-annBefore != 3_999 || balance(owner, walletEUR) != 1 {
		t.Fatalf("the return again = %d %s, or paid twice", code, body)
	}
	if code, _, body := call(person(ann), http.MethodPost, pot+"/add", addSigned(ann, add("a3", 100))); code != http.StatusConflict {
		t.Fatalf("an add to a closed pot = %d %s, want 409", code, body)
	}

	// A group chat without a room: its admin opens a pot, which opens a private room of the chat's people.
	group := []byte("b6841-group")
	exec(`INSERT INTO chat_groups (group_id) VALUES ($1)`, group)
	for ws, role := range map[string]string{owner: "admin", ann: "member", bob: "member"} {
		handle := strings.TrimPrefix(ws, "ws-b6841-") + ".b6841"
		exec(`INSERT INTO chat_profiles (id, user_id, workspace_id, handle, handle_key, name) VALUES ($1, $2, $2, $3, $3, $3)`, "cp_b6841_"+handle, ws, handle)
		exec(`INSERT INTO chat_group_roles (group_id, user_id, role) VALUES ($1, $2, $3)`, group, ws, role)
	}
	groupPot := "/v1/chat/groups/" + base64.RawURLEncoding.EncodeToString(group) + "/pot"
	gdraft := map[string]any{"title": "Flat", "currency": "EUR", "goal_minor": 0}
	if code, _, body := call(person(ann), http.MethodPost, groupPot, gdraft); code != http.StatusForbidden {
		t.Fatalf("a chat's member opens its pot = %d %s, want 403", code, body)
	}
	if code, _, body := call(person(stranger), http.MethodPost, groupPot, gdraft); code != http.StatusNotFound {
		t.Fatalf("someone not in the chat opens its pot = %d %s, want 404", code, body)
	}
	code, gp, body := call(person(owner), http.MethodPost, groupPot, gdraft)
	if code != http.StatusCreated || gp["split_line"] != "Split equally between 3" {
		t.Fatalf("the chat's admin opens its pot = %d %s, want 201 split between its 3 people", code, body)
	}
	var linked []byte
	var visibility string
	if err := pool.QueryRow(ctx, `SELECT chat_group_id, visibility FROM rooms WHERE id = $1`, gp["room_id"]).Scan(&linked, &visibility); err != nil ||
		string(linked) != string(group) || visibility != rooms.Private {
		t.Fatalf("the chat's room = %q %s (%v), want private and holding the chat", linked, visibility, err)
	}
	if code, _, body := call(person(owner), http.MethodPost, groupPot, gdraft); code != http.StatusConflict {
		t.Fatalf("a second pot for the chat = %d %s, want 409", code, body)
	}
}
