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
	"sync"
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

// B68.42 — gift drops in a group, through Lens's routes on a migrated schema. A drop unsigned, or signed for another
// total, is refused; signed, it moves nothing until a share is claimed. Each claim is a payment from the sender to the
// claimer through pay-a-person: one entry of two postings, the sender's −share and the claimer's +share, one
// person_payments row and one claim. A second claim, the sender's own, an expired drop and an agent's key are refused
// with nothing posted; a claimer who fails screening gets nothing and their share stays with the sender; once every
// share is claimed the next claim is refused, and the claims never add up to more than the total. Anyone not in the
// chat is not told the drop exists.
func TestB6842_GiftDropsInAGroup(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const sender = "ws-b6842-ada"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	verified := func(ws, name string) {
		exec(`INSERT INTO workspace_verifications (workspace_id, level, subject, method, status, evidence_ref, verified_name)
			VALUES ($1, 2, 'person', 'test', 'completed', $2, $3)`, ws, "ev-"+ws, name)
	}
	confirmedAccounts(t, pool, sender)
	verified(sender, "Ada Lovelace")
	b := newB468Payer(t, pool, sender, "EUR", economy.OutsidePayee{Name: "Grace Hopper", Country: "DE", IBAN: "DE89370400440532013000", BIC: "COBADEFFXXX"},
		func(store *economy.DualTokenStore, r *partners.Registry) *money.Registry {
			return sandboxMoneyLayer(t, pool, store, r)
		})
	store := b.store
	var senderEUR, senderPartner string
	if err := pool.QueryRow(ctx, `SELECT (SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'company' AND currency = 'EUR'),
		(SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'partner' AND currency = 'EUR')`, sender).Scan(&senderEUR, &senderPartner); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PostMoney(ctx, economy.MoneyEntry{WorkspaceID: sender, Capability: economy.CapabilityPaymentsIn, Kind: "test_top_up",
		IdempotencyKey: "b6842-top-up", Funding: economy.FundingTest, Counterparty: "Test payer", Postings: []economy.MoneyPosting{
			{AccountID: senderPartner, AmountMinor: -1_200}, {AccountID: senderEUR, AmountMinor: 1_200}}}); err != nil {
		t.Fatal(err)
	}
	phone, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&phone.PublicKey)
	exec(`UPDATE workspace_device_keys SET public_key = $2 WHERE id = $1`, "dev_"+sender, spki)

	// The chat: Ada, and four people with a euro account each — Zed's name is on the test sanctions list — and Sam,
	// who is in no chat.
	group := []byte("b6842-group")
	exec(`INSERT INTO chat_groups (group_id) VALUES ($1)`, group)
	inChat := func(user, handle, role string) {
		exec(`INSERT INTO chat_profiles (id, user_id, workspace_id, handle, handle_key, name) VALUES ($1, $2, $2, $3, $3, $3)`, "cp_b6842_"+handle, user, handle+".b6842")
		if role != "" {
			exec(`INSERT INTO chat_group_roles (group_id, user_id, role) VALUES ($1, $2, $3)`, group, user, role)
		}
	}
	inChat(sender, "ada", "admin")
	eur := map[string]string{}
	phones := 0
	person := func(id, fullName, role string) string {
		t.Helper()
		identity := "test|b6842-" + id
		phones++
		ws := workspace.FirstAccountID(identity)
		exec(`INSERT INTO people (id, phone, identity, phone_sandbox, phone_confirmed_at) VALUES ($1, $2, $3, true, now())`, "b6842-"+id, "+44770090"+string(rune('0'+phones))+"42", identity)
		exec(`INSERT INTO workspaces (id, name, cache_prefix, account_type, money_kind) VALUES ($1, $2, $1, 'personal', 'hybrid')`, ws, id)
		confirmedAccounts(t, pool, ws)
		a, err := store.OpenCurrencyAccount(ctx, ws, "", "EUR", "test")
		if err != nil {
			t.Fatal(err)
		}
		verified(ws, fullName) // after the account: the test partner opens none for a name on its sanctions list
		eur[ws] = a.ID
		if _, err := store.SetPersonFinding(ctx, "b6842-"+id, economy.PersonFindingChange{}); err != nil {
			t.Fatal(err)
		}
		inChat(ws, id, role)
		return ws
	}
	ann, bob, cy, zed := person("ann", "Ann Adams", "member"), person("bob", "Bob Brown", "member"), person("cy", "Cy Cole", "member"),
		person("zed", "Zed TestSanction", "member")
	dan, sam := person("dan", "Dan Dunn", "member"), person("sam", "Sam Stone", "")

	r := chi.NewRouter()
	mountGiftDropRoutes(r, store)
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
	as := func(ws string) *auth.AuthContext {
		return &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: ws, Scopes: []string{auth.ScopeKeys}}
	}
	gifts := "/v1/chat/groups/" + base64.RawURLEncoding.EncodeToString(group) + "/gifts"
	expires := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	drop := func(key string, total int64, shares int) map[string]any {
		return map[string]any{"total_minor": total, "currency": "EUR", "shares": shares, "expires_at": expires, "note": "Drinks on me",
			"idempotency_key": key}
	}
	signed := func(asked, body map[string]any) map[string]any {
		t.Helper()
		code, ch, raw := call(as(sender), http.MethodPost, gifts+"/challenge", asked)
		challenge, _ := ch["challenge"].(string)
		if code != http.StatusOK || challenge == "" {
			t.Fatalf("the drop's challenge = %d %s", code, raw)
		}
		h := sha256.Sum256(devicekey.Message(challenge))
		sig, _ := ecdsa.SignASN1(rand.Reader, phone, h[:])
		out := map[string]any{"assertion": map[string]string{"device_id": "dev_" + sender, "challenge": challenge,
			"signature": base64.RawURLEncoding.EncodeToString(sig)}}
		for k, v := range body {
			out[k] = v
		}
		return out
	}
	ledger := func() string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT p.account_id, p.amount_minor FROM money_entries e JOIN money_postings p ON p.entry_id = e.id
			WHERE e.kind = 'person_payment' ORDER BY e.created_at, e.id, p.line`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var acct string
			var amount int64
			_ = rows.Scan(&acct, &amount)
			out = append(out, acct+" "+jsonOf(amount))
		}
		return strings.Join(out, "; ")
	}
	balance := func(ws, acct string) int64 {
		t.Helper()
		got, err := store.Balance(ctx, ws, acct)
		if err != nil {
			t.Fatal(err)
		}
		return got.TestMinor
	}

	// Unsigned, signed for another total, or open longer than 24 hours, nothing is dropped.
	if code, _, body := call(as(sender), http.MethodPost, gifts, drop("g1", 1_000, 3)); code != http.StatusForbidden {
		t.Fatalf("an unsigned drop = %d %s, want 403", code, body)
	}
	if code, _, body := call(as(sender), http.MethodPost, gifts, signed(drop("g1", 1, 1), drop("g1", 1_000, 3))); code != http.StatusForbidden {
		t.Fatalf("a drop signed for another total = %d %s, want 403", code, body)
	}
	long := drop("g9", 1_000, 3)
	long["expires_at"] = time.Now().Add(25 * time.Hour).UTC()
	if code, _, body := call(as(sender), http.MethodPost, gifts+"/challenge", long); code != http.StatusBadRequest {
		t.Fatalf("a drop open 25 hours = %d %s, want 400", code, body)
	}
	if code, _, body := call(as(sam), http.MethodPost, gifts+"/challenge", drop("s1", 1_000, 3)); code != http.StatusNotFound {
		t.Fatalf("someone not in the chat drops a gift = %d %s, want 404", code, body)
	}
	// An agent's own key neither drops nor claims.
	if err := store.AttachAgentKey(ctx, sender, b.acct.AgentID, "key-b6842-agent"); err != nil {
		t.Fatal(err)
	}
	agentKey := &auth.AuthContext{WorkspaceID: sender, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-b6842-agent", Scopes: []string{auth.ScopeProxy}}
	if code, _, body := call(agentKey, http.MethodPost, gifts+"/challenge", drop("k1", 1_000, 3)); code != http.StatusForbidden {
		t.Fatalf("an agent's key drops = %d %s, want 403", code, body)
	}

	// Signed, it is dropped: €10.00 in three shares of 333, and nothing moves yet. The same key again answers the drop.
	g1 := signed(drop("g1", 1_000, 3), drop("g1", 1_000, 3))
	code, dropped, body := call(as(sender), http.MethodPost, gifts, g1)
	id, _ := dropped["id"].(string)
	if code != http.StatusCreated || id == "" || dropped["share_minor"] != float64(333) || dropped["shares_left"] != float64(3) ||
		dropped["mine"] != true || dropped["may_claim"] != false || dropped["from"] != "Ada L." {
		t.Fatalf("the signed drop = %d %s, want 201 with three shares of 333, the sender's and not theirs to claim", code, body)
	}
	if code, again, body := call(as(sender), http.MethodPost, gifts, g1); code != http.StatusCreated || again["id"] != id {
		t.Fatalf("the drop again = %d %s, want the same drop", code, body)
	}
	if got := ledger(); got != "" {
		t.Fatalf("dropping moved money: %q", got)
	}
	card := "/v1/chat/gifts/" + id
	if code, read, body := call(as(ann), http.MethodGet, card, nil); code != http.StatusOK || read["may_claim"] != true || read["mine"] != false ||
		read["group_id"] != base64.RawURLEncoding.EncodeToString(group) {
		t.Fatalf("Ann reads the card = %d %s, want hers to claim, in this chat", code, body)
	}
	if code, _, body := call(as(sam), http.MethodGet, card, nil); code != http.StatusNotFound {
		t.Fatalf("someone not in the chat reads the drop = %d %s, want 404", code, body)
	}
	if code, _, body := call(as(sam), http.MethodPost, card+"/claim", nil); code != http.StatusNotFound {
		t.Fatalf("someone not in the chat claims = %d %s, want 404", code, body)
	}

	// The sender has no claim of their own, and an agent's key claims nothing.
	if code, _, body := call(as(sender), http.MethodPost, card+"/claim", nil); code != http.StatusForbidden || !strings.Contains(body, "This gift is yours") {
		t.Fatalf("the sender claims their own = %d %s, want 403", code, body)
	}
	if code, _, body := call(agentKey, http.MethodPost, card+"/claim", nil); code != http.StatusForbidden {
		t.Fatalf("an agent's key claims = %d %s, want 403", code, body)
	}
	// Zed fails screening: nothing moves, and the share stays with the sender.
	if code, _, body := call(as(zed), http.MethodPost, card+"/claim", nil); code != http.StatusForbidden || body != `{"error":"This share can't be paid to you just now"}`+"\n" {
		t.Fatalf("a claimer who fails screening = %d %s, want 403", code, body)
	}
	if got, _, _ := call(as(ann), http.MethodGet, card, nil); ledger() != "" || balance(zed, eur[zed]) != 0 {
		t.Fatalf("a refused claim moved money: %q", ledger())
	} else if got != http.StatusOK {
		t.Fatal(got)
	}

	// Ann claims: one payment of 333 from Ada to Ann, one claim.
	code, claimed, body := call(as(ann), http.MethodPost, card+"/claim", nil)
	claim, _ := claimed["claim"].(map[string]any)
	if code != http.StatusCreated || claim["amount_minor"] != float64(333) || claim["share"] != float64(1) ||
		claimed["gift"].(map[string]any)["shares_left"] != float64(2) || claimed["gift"].(map[string]any)["claimed"] != true {
		t.Fatalf("Ann claims = %d %s, want 201 with share 1 of 333 and two left", code, body)
	}
	want := senderEUR + " -333; " + eur[ann] + " 333"
	if got := ledger(); got != want {
		t.Fatalf("the ledger = %q, want %q", got, want)
	}
	var ppTo, ppFrom string
	if err := pool.QueryRow(ctx, `SELECT from_account_id, to_account_id FROM person_payments WHERE id = $1`, claim["entry_id"]).Scan(&ppFrom, &ppTo); err != nil ||
		ppFrom != senderEUR || ppTo != eur[ann] {
		t.Fatalf("the payment row = %s → %s (%v), want Ada's account to Ann's", ppFrom, ppTo, err)
	}
	// A second claim by Ann is refused and moves nothing.
	if code, _, body := call(as(ann), http.MethodPost, card+"/claim", nil); code != http.StatusConflict || !strings.Contains(body, "claimed your share") {
		t.Fatalf("Ann's second claim = %d %s, want 409", code, body)
	}
	if got := ledger(); got != want {
		t.Fatalf("a second claim moved money: %q", got)
	}

	// Bob and Cy take the last two shares; Dan finds none left. The claims are 999 of the 1000: the rounding's 1 and
	// Zed's refused share were never taken from Ada.
	for _, ws := range []string{bob, cy} {
		if code, _, body := call(as(ws), http.MethodPost, card+"/claim", nil); code != http.StatusCreated {
			t.Fatalf("%s claims = %d %s", ws, code, body)
		}
	}
	if code, _, body := call(as(dan), http.MethodPost, card+"/claim", nil); code != http.StatusConflict || !strings.Contains(body, "Every share") {
		t.Fatalf("a claim with no share left = %d %s, want 409", code, body)
	}
	if code, _, body := call(as(zed), http.MethodPost, card+"/claim", nil); code != http.StatusConflict {
		t.Fatalf("Zed once every share is claimed = %d %s, want 409", code, body)
	}
	var claims int
	var sum int64
	if err := pool.QueryRow(ctx, `SELECT count(*), COALESCE(sum(amount_minor), 0)::bigint FROM gift_claims WHERE drop_id = $1`, id).Scan(&claims, &sum); err != nil ||
		claims != 3 || sum != 999 {
		t.Fatalf("the claims = %d summing to %d (%v), want 3 summing to 999, never more than the total", claims, sum, err)
	}
	if a, bb, c, s := balance(ann, eur[ann]), balance(bob, eur[bob]), balance(cy, eur[cy]), balance(sender, senderEUR); a != 333 || bb != 333 || c != 333 || s != 201 {
		t.Fatalf("Ann %d, Bob %d, Cy %d and Ada %d; want 333 each and Ada 1200 − 999 = 201", a, bb, c, s)
	}
	// Even written straight to the table, a fourth share is refused.
	if _, err := pool.Exec(ctx, `INSERT INTO gift_claims (drop_id, share, claimer_workspace_id, claimer_user_id, claimer_person_id, amount_minor, entry_id)
		VALUES ($1, 4, $2, $2, 'b6842-dan', 333, 'b6842-forged')`, id, dan); err == nil {
		t.Fatal("a fourth share of a three-share drop was written")
	}

	// A drop that expired: the claim is refused and nothing moves.
	g2 := signed(drop("g2", 100, 2), drop("g2", 100, 2))
	code, d2, body := call(as(sender), http.MethodPost, gifts, g2)
	if code != http.StatusCreated {
		t.Fatalf("the second drop = %d %s", code, body)
	}
	exec(`UPDATE gift_drops SET created_at = now() - interval '3 hours', expires_at = now() - interval '1 hour' WHERE id = $1`, d2["id"])
	before := ledger()
	if code, _, body := call(as(dan), http.MethodPost, "/v1/chat/gifts/"+d2["id"].(string)+"/claim", nil); code != http.StatusConflict || !strings.Contains(body, "expired") {
		t.Fatalf("a claim on an expired drop = %d %s, want 409", code, body)
	}
	// A drop bigger than what Ada holds: the claim her account can't cover fails with nothing moved.
	g3 := signed(drop("g3", 1_000, 2), drop("g3", 1_000, 2))
	code, d3, body := call(as(sender), http.MethodPost, gifts, g3)
	if code != http.StatusCreated {
		t.Fatalf("the third drop = %d %s", code, body)
	}
	if code, _, body := call(as(dan), http.MethodPost, "/v1/chat/gifts/"+d3["id"].(string)+"/claim", nil); code != http.StatusConflict || body != `{"error":"This gift can't be paid out just now"}`+"\n" {
		t.Fatalf("a claim Ada's account can't cover = %d %s, want 409", code, body)
	}
	if got := ledger(); got != before || balance(dan, eur[dan]) != 0 {
		t.Fatalf("a refused claim moved money: %q", got)
	}

	// Four people claim two shares at once: two are paid, two are refused, and the claims stay within the total.
	g4 := signed(drop("g4", 100, 2), drop("g4", 100, 2))
	code, d4, body := call(as(sender), http.MethodPost, gifts, g4)
	if code != http.StatusCreated {
		t.Fatalf("the fourth drop = %d %s", code, body)
	}
	codes := make(chan int, 4)
	var wg sync.WaitGroup
	for _, ws := range []string{ann, bob, cy, dan} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, _, _ := call(as(ws), http.MethodPost, "/v1/chat/gifts/"+d4["id"].(string)+"/claim", nil)
			codes <- c
		}()
	}
	wg.Wait()
	close(codes)
	paid := 0
	for c := range codes {
		if c == http.StatusCreated {
			paid++
		} else if c != http.StatusConflict {
			t.Fatalf("a claim at once = %d, want 201 or 409", c)
		}
	}
	if err := pool.QueryRow(ctx, `SELECT count(*), COALESCE(sum(amount_minor), 0)::bigint FROM gift_claims WHERE drop_id = $1`, d4["id"]).Scan(&claims, &sum); err != nil ||
		paid != 2 || claims != 2 || sum != 100 || balance(sender, senderEUR) != 101 {
		t.Fatalf("claims at once: %d paid, %d claims of %d, Ada holds %d (%v); want 2 claims of 100 and Ada 101", paid, claims, sum, balance(sender, senderEUR), err)
	}

	// One share a person: Bob's second account, in the chat under its own chat id, finds his share claimed.
	const bobCo = "ws-b6842-bobco"
	exec(`INSERT INTO workspaces (id, name, cache_prefix, account_type, money_kind) VALUES ($1, 'bobco', $1, 'personal', 'hybrid')`, bobCo)
	exec(`INSERT INTO person_accounts (workspace_id, person_key) SELECT $1, person_key FROM people_found WHERE person_id = 'b6842-bob'`, bobCo)
	inChat(bobCo, "bobco", "member")
	g5 := signed(drop("g5", 20, 2), drop("g5", 20, 2))
	code, d5, body := call(as(sender), http.MethodPost, gifts, g5)
	if code != http.StatusCreated {
		t.Fatalf("the fifth drop = %d %s", code, body)
	}
	if code, _, body := call(as(bob), http.MethodPost, "/v1/chat/gifts/"+d5["id"].(string)+"/claim", nil); code != http.StatusCreated {
		t.Fatalf("Bob claims = %d %s", code, body)
	}
	if code, _, body := call(as(bobCo), http.MethodPost, "/v1/chat/gifts/"+d5["id"].(string)+"/claim", nil); code != http.StatusConflict ||
		!strings.Contains(body, "claimed your share") || balance(sender, senderEUR) != 91 {
		t.Fatalf("Bob again under another chat id = %d %s, Ada holds %d; want 409 and Ada 101 − 10 = 91", code, body, balance(sender, senderEUR))
	}
}
