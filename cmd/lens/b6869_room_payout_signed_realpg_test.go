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

	"github.com/talyvor/lens/internal/areas"
	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/devicekey"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/rooms"
)

// B68.69 — a Room's payout is signed with the owner's passkey or phone key, as pay-a-person is. The challenge binds the
// room, its terms version and split rule, the amount, the currency, the funding and every member's share, so once the
// owner's workspace has a key a payout unsigned, or signed over another amount, another share or another room, or with
// an assertion already spent, is 403 and nothing moves: no earnings payout and no money entry. A workspace with no key
// pays as before; a member who is not the owner is 403 and another workspace 404. The route is Rooms', so a workspace
// that never had the marketplace switched on reaches it.
func TestB6869_ARoomPayoutIsSignedWithTheOwnersKey(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const owner, author, stranger = "ws-b6869-owner", "ws-b6869-author", "ws-b6869-stranger"
	for _, ws := range []string{author, stranger} {
		if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix, synthetic, company) VALUES ($1, $1, $1, true, true)`, ws); err != nil {
			t.Fatal(err)
		}
	}
	pays := newB468Payer(t, pool, owner, "GBP", economy.OutsidePayee{Name: "Ada Lovelace", Country: "GB", SortCode: "200000", AccountNumber: "55779911"},
		func(s *economy.DualTokenStore, reg *partners.Registry) *money.Registry {
			return sandboxMoneyLayer(t, pool, s, reg)
		})
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Two rooms of the owner's, each paying out of a wallet of the owner's pounds, the owner deciding the split with the author.
	second, err := pays.store.CreateAgent(ctx, owner, "Room B", "owner")
	if err != nil {
		t.Fatal(err)
	}
	secondAcct, err := pays.store.OpenCurrencyAccount(ctx, owner, second.ID, "GBP", "test")
	if err != nil {
		t.Fatal(err)
	}
	var partnerAccount string
	if err := pool.QueryRow(ctx, `SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'partner' AND currency = 'GBP'`, owner).Scan(&partnerAccount); err != nil {
		t.Fatal(err)
	}
	if _, err := pays.store.PostMoney(ctx, economy.MoneyEntry{WorkspaceID: owner, Capability: economy.CapabilityPaymentsIn, Kind: "test_top_up",
		IdempotencyKey: "top-up-b6869", Funding: economy.FundingTest, Counterparty: "Test payer", Postings: []economy.MoneyPosting{
			{AccountID: partnerAccount, AmountMinor: -50000}, {AccountID: secondAcct.ID, AmountMinor: 50000}}}); err != nil {
		t.Fatal(err)
	}
	for room, wallet := range map[string]string{"room_b6869_a": pays.acct.AgentID, "room_b6869_b": second.ID} {
		exec(`INSERT INTO rooms (id, owner_workspace_id, title, wallet_agent_id) VALUES ($1, $2, 'B68.69', $3)`, room, owner, wallet)
		exec(`INSERT INTO room_terms (room_id, version, split_rule, remix_share_bps, default_price_usd_micros, spend_policy)
			VALUES ($1, 1, 'owner_decides', 0, 0, 'owner_only')`, room)
		exec(`INSERT INTO room_members (room_id, workspace_id, role, terms_version, joined_at) VALUES
			($1, $2, 'owner', 1, now() - interval '1 minute'), ($1, $3, 'member', 1, now())`, room, owner, author)
	}
	b4611Verify(t, pays.store, owner, "Olu Owner")
	b4611Verify(t, pays.store, author, "Ann Author")

	r := chi.NewRouter()
	r.Group(func(g chi.Router) {
		g.Use(areaGate(areas.NewStore(pool))) // no workspace here ever has the marketplace switched on
		mountMoneyEarningsRoutes(g, pays.store, rooms.NewStore(pool, 3000))
	})
	call := func(ws, path, key string, body map[string]any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
		req.Header.Set("Idempotency-Key", key)
		req = req.WithContext(auth.WithAuthContext(req.Context(),
			&auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-" + ws, Scopes: []string{auth.ScopeKeys}}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		if out == nil {
			out = map[string]any{"body": w.Body.String()}
		}
		return w.Code, out
	}
	split := func(amount int64, ownerBPS int) map[string]any {
		return map[string]any{"amount_minor": amount, "currency": "GBP", "shares": map[string]int{owner: ownerBPS, author: 10_000 - ownerBPS}}
	}
	payouts := func(room string) string { return "/v1/rooms/" + room + "/payouts" }
	// moved is every earnings payout the owner made and every money entry they posted, so "nothing moves" is a ledger fact.
	moved := func() (payoutRows, entries int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM money_earnings_payouts WHERE workspace_id = $1),
			(SELECT count(*) FROM money_entries WHERE workspace_id = $1 AND idempotency_key LIKE 'earnings_payout%')`, owner).Scan(&payoutRows, &entries); err != nil {
			t.Fatal(err)
		}
		return payoutRows, entries
	}
	refused := func(what string, code int, out map[string]any, want int) {
		t.Helper()
		p0, e0 := moved()
		if code != want {
			t.Fatalf("%s = %d %v; want %d", what, code, out, want)
		}
		if p1, e1 := moved(); p1 != p0 || e1 != e0 {
			t.Fatalf("%s moved money: %d payouts and %d entries after %d and %d", what, p1, e1, p0, e0)
		}
	}
	paidOnce := func(room, key string, amount int64) {
		t.Helper()
		var n, recipients int
		var sum int64
		var held int64
		if err := pool.QueryRow(ctx, `SELECT count(*), count(DISTINCT recipient_workspace_id), COALESCE(sum(amount_minor), 0)::bigint
			FROM money_earnings_payouts WHERE workspace_id = $1 AND kind = 'room_split' AND source = $2`, owner, "room:"+room+":"+key).Scan(&n, &recipients, &sum); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT COALESCE(sum(p.amount_minor), 0)::bigint FROM money_entries e JOIN money_postings p ON p.entry_id = e.id
			JOIN money_earnings_payouts o ON e.idempotency_key = 'earnings_payout:' || o.id || ':hold'
			WHERE e.workspace_id = $1 AND o.source = $2 AND p.account_id = o.account_id`, owner, "room:"+room+":"+key).Scan(&held); err != nil {
			t.Fatal(err)
		}
		if n != 2 || recipients != 2 || sum != amount || held != -amount {
			t.Fatalf("%s %s paid %d payouts to %d members summing to %d, %d off the room's wallet; want each member once, the parts and the ledger at %d",
				room, key, n, recipients, sum, held, amount)
		}
	}

	// No key: the owner pays out as before, and the route is reached without the marketplace.
	exec(`DELETE FROM workspace_device_keys WHERE workspace_id = $1`, owner)
	if code, out := call(owner, payouts("room_b6869_a"), "nokey", split(1000, 5000)); code != http.StatusOK {
		t.Fatalf("a no-key workspace's room payout = %d %v; want 200 as today", code, out)
	}
	paidOnce("room_b6869_a", "nokey", 1000)

	// The owner's phone key.
	phone, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&phone.PublicKey)
	exec(`INSERT INTO workspace_device_keys (id, workspace_id, platform, public_key, attestation) VALUES ('dev-b6869', $1, 'test', $2, '')`, owner, spki)
	challenge := func(room, key string, body map[string]any) map[string]any {
		t.Helper()
		code, out := call(owner, payouts(room)+"/challenge", key, body)
		c, _ := out["challenge"].(string)
		if code != http.StatusOK || c == "" {
			t.Fatalf("the payout's challenge = %d %v", code, out)
		}
		h := sha256.Sum256(devicekey.Message(c))
		sig, _ := ecdsa.SignASN1(rand.Reader, phone, h[:])
		return map[string]any{"device_id": "dev-b6869", "challenge": c, "signature": base64.RawURLEncoding.EncodeToString(sig)}
	}
	with := func(body map[string]any, a map[string]any) map[string]any {
		out := map[string]any{"assertion": a}
		for k, v := range body {
			out[k] = v
		}
		return out
	}

	code, out := call(owner, payouts("room_b6869_a"), "k-unsigned", split(1000, 5000))
	refused("an unsigned payout", code, out, http.StatusForbidden)

	a := challenge("room_b6869_a", "k-amount", split(1000, 5000))
	code, out = call(owner, payouts("room_b6869_a"), "k-amount", with(split(2000, 5000), a))
	refused("a payout signed for another amount", code, out, http.StatusForbidden)

	a = challenge("room_b6869_a", "k-share", split(1000, 5000))
	code, out = call(owner, payouts("room_b6869_a"), "k-share", with(split(1000, 3000), a))
	refused("a payout signed for another share", code, out, http.StatusForbidden)

	a = challenge("room_b6869_a", "k-room", split(1000, 5000))
	code, out = call(owner, payouts("room_b6869_b"), "k-room", with(split(1000, 5000), a))
	refused("a payout signed for another room", code, out, http.StatusForbidden)

	// Signed as asked: each member is paid once and the parts sum to the amount; asked again, it answers as it stands.
	a = challenge("room_b6869_a", "k-signed", split(1000, 4000))
	if code, out := call(owner, payouts("room_b6869_a"), "k-signed", with(split(1000, 4000), a)); code != http.StatusOK {
		t.Fatalf("a signed room payout = %d %v; want 200", code, out)
	}
	paidOnce("room_b6869_a", "k-signed", 1000)
	if code, out := call(owner, payouts("room_b6869_a"), "k-signed", with(split(1000, 4000), a)); code != http.StatusOK {
		t.Fatalf("the signed room payout again = %d %v; want 200, as it stands", code, out)
	}
	paidOnce("room_b6869_a", "k-signed", 1000)

	// Its assertion, spent, pays no other payout.
	code, out = call(owner, payouts("room_b6869_a"), "k-replay", with(split(1000, 4000), a))
	refused("a replayed assertion", code, out, http.StatusForbidden)

	// A member who is not the owner is refused; a workspace outside the room is not told it exists.
	code, out = call(author, payouts("room_b6869_a"), "k-member", split(1000, 5000))
	refused("a member's payout", code, out, http.StatusForbidden)
	code, out = call(stranger, payouts("room_b6869_a"), "k-stranger", split(1000, 5000))
	refused("another workspace's payout", code, out, http.StatusNotFound)
	code, out = call(stranger, payouts("room_b6869_a")+"/challenge", "k-stranger", split(1000, 5000))
	refused("another workspace's payout challenge", code, out, http.StatusNotFound)
}
