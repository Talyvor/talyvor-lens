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

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/devicekey"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
)

// B69.12 on real Postgres — a later refund goes back to the people who paid, in the same shares. The owner, Ann and Bob
// share a group with Juno, the owner's agent, whose plan is a string quartet (€45.00, Ann and Bob go) and a comedy
// night (€22.00, all three go), split by item: the owner pays €7.34, Ann and Bob €29.83 each. Every share paid, the
// owner's yes books both from the plan's pot. Then the Sandbox test service refunds:
//   - €10.01 of the comedy: €3.33 each back to the owner, Ann and Bob (floor of 1001 × 734 or 733 ÷ 2200), and the 2
//     cents the rounding leaves to the owner, recorded on the refund. A receipt for each in the group.
//   - €10.00 of the quartet: €5.00 each to Ann and Bob, and nothing to the owner, who did not pay for it.
//   - The quartet's refund sent again returns nothing more; more than the rest of its price is refused.
//   - No money is created: the accounts hold exactly the €20.01 the service returned more than before.
//
// A plan Juno booked from its own account alone has its refund come back to Juno's account.
func TestB6912_ARefundGoesBackToThePayersInTheSameShares(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newB621World(t, "ws-b6912")
	store, ws, juno, pool := w.b.store, w.ws, w.payer, w.pool
	store.SetServiceDoors(partners.NewServiceDoors("", ""))
	store.SetPersonLookupsPerHour(1000)
	if _, err := store.SetAgentRules(ctx, ws, juno, economy.AgentRules{Currency: "EUR", MaxPerPaymentMinor: 300_00, ApprovalAboveMinor: 20_00}); err != nil {
		t.Fatal(err)
	}
	kek := make([]byte, envelope.KEKLen)
	_, _ = rand.Read(kek)
	ring, err := envelope.NewKeyring(kek)
	if err != nil {
		t.Fatal(err)
	}
	store.SetTravellerKeyring(ring)
	goer, err := store.AddTraveller(ctx, ws, economy.TravellerInput{GivenNames: "Juno", Surname: "Marchetti"})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	sign := func(k *ecdsa.PrivateKey, deviceID, challenge string) *passkey.Assertion {
		h := sha256.Sum256(devicekey.Message(challenge))
		sig, _ := ecdsa.SignASN1(rand.Reader, k, h[:])
		return &passkey.Assertion{DeviceID: deviceID, Challenge: challenge, Signature: base64.RawURLEncoding.EncodeToString(sig)}
	}
	g := economy.ServiceGrant{Abilities: []string{"search", "book"}, LimitMinor: 500_00, Currency: "EUR"}
	_, challenge, _, err := store.ServiceGrantChallenge(ctx, ws, juno, "sandbox", g)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.GrantAgentService(ctx, ws, juno, "sandbox", g, sign(w.phone, "dev_"+ws, challenge)); err != nil {
		t.Fatal(err)
	}

	const ann, bob, owner = "ws-b6912-ann", "ws-b6912-bob", "owner"
	eur := map[string]string{}
	keys := map[string]*ecdsa.PrivateKey{ws: w.phone}
	topUp := func(in, acct string) {
		t.Helper()
		var partner string
		if err := pool.QueryRow(ctx, `SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'partner' AND currency = 'EUR'`, in).Scan(&partner); err != nil {
			t.Fatal(err)
		}
		if _, err := store.PostMoney(ctx, economy.MoneyEntry{WorkspaceID: in, Capability: economy.CapabilityPaymentsIn, Kind: "test_top_up",
			IdempotencyKey: "top-up-" + in, Funding: economy.FundingTest, Counterparty: "Test payer", Postings: []economy.MoneyPosting{
				{AccountID: partner, AmountMinor: -200_00}, {AccountID: acct, AmountMinor: 200_00}}}); err != nil {
			t.Fatal(err)
		}
	}
	var company string
	if err := pool.QueryRow(ctx, `SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'company' AND currency = 'EUR'`, ws).Scan(&company); err != nil {
		t.Fatal(err)
	}
	eur[owner] = company
	topUp(ws, eur[owner])
	for person, name := range map[string]string{ann: "Ann Archer", bob: "Bob Baker"} {
		exec(`INSERT INTO workspaces (id, name, cache_prefix, account_type, money_kind) VALUES ($1, $2, $1, 'personal', 'hybrid')`, person, name)
		confirmedAccounts(t, pool, person)
		exec(`INSERT INTO workspace_verifications (workspace_id, level, subject, method, status, evidence_ref, verified_name)
			VALUES ($1, 2, 'person', 'test', 'completed', $2, $3)`, person, "ev-"+person, name)
		a, err := store.OpenCurrencyAccount(ctx, person, "", "EUR", "test")
		if err != nil {
			t.Fatal(err)
		}
		eur[person] = a.ID
		topUp(person, a.ID)
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		spki, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
		exec(`INSERT INTO workspace_device_keys (id, workspace_id, platform, public_key, attestation, push_token) VALUES ($1, $2, 'test', $3, '\x00', 'tok')`,
			"dev_"+person, person, spki)
		keys[person] = k
	}
	group := []byte("talyvor-b6912-group")
	exec(`INSERT INTO chat_groups (group_id) VALUES ($1)`, group)
	profile := map[string]string{}
	for i, u := range []string{owner, ann, bob} {
		profile[u] = "cp_b6912_" + strings.TrimPrefix(u, "ws-b6912-")
		exec(`INSERT INTO chat_profiles (id, user_id, workspace_id, handle, handle_key, name) VALUES ($1, $2, $2, $3, $3, $4)`,
			profile[u], u, "b6912_"+strings.TrimPrefix(u, "ws-b6912-"), strings.TrimPrefix(u, "ws-b6912-"))
		exec(`INSERT INTO chat_group_roles (group_id, user_id, role, joined_at) VALUES ($1, $2, 'member', now() + make_interval(secs => $3))`, group, u, i)
	}
	q := partners.ServiceQuery{Kind: "events", FromDate: time.Now().UTC().AddDate(0, 0, 20).Format(time.DateOnly), People: 1, Currency: "EUR"}
	if _, err := store.SearchService(ctx, ws, juno, "sandbox", q); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().AddDate(0, 0, 20).Format("20060102")
	quartet, comedy := "test_event-quartet_"+stamp, "test_event-comedy_"+stamp // €45.00, €22.00
	plan := func(title string, refs ...string) (string, map[string]string) {
		t.Helper()
		p, err := store.CreatePlan(ctx, ws, juno, title, 3)
		if err != nil {
			t.Fatal(err)
		}
		items := map[string]string{}
		for _, ref := range refs {
			_, it, err := store.AddPlanOption(ctx, ws, juno, p.ID, "sandbox", ref, economy.PlanItemChosen)
			if err != nil {
				t.Fatal(err)
			}
			items[ref] = it.ID
		}
		return p.ID, items
	}

	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(workspaceIsolationMiddleware)
		mountPlanPotRoutes(authed, store)
		mountPlanBookingRoutes(authed, store)
	})
	call := func(who *auth.AuthContext, method, path string, body any) (int, map[string]any, string) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out, rec.Body.String()
	}
	ownerSide := &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: owner, Scopes: []string{auth.ScopeKeys}}
	payerWS := map[string]string{owner: ws, ann: ann, bob: bob}
	groupPath := "/v1/chat/groups/" + base64.RawURLEncoding.EncodeToString(group) + "/plans/"
	pay := func(u, planID string, minor int64) {
		t.Helper()
		who := &auth.AuthContext{WorkspaceID: payerWS[u], AuthMethod: auth.MethodJWT, UserID: u}
		body := map[string]any{"amount_minor": minor, "currency": "EUR"}
		code, ch, raw := call(who, http.MethodPost, groupPath+planID+"/pot/challenge", body)
		if code != http.StatusOK {
			t.Fatalf("%s's challenge = %d %s", u, code, raw)
		}
		body["assertion"] = sign(keys[payerWS[u]], "dev_"+payerWS[u], ch["challenge"].(string))
		if code, _, raw = call(who, http.MethodPost, groupPath+planID+"/pot/pay", body); code != http.StatusCreated {
			t.Fatalf("%s pays = %d %s", u, code, raw)
		}
	}
	balance := func(in, acct string) int64 {
		t.Helper()
		b, err := store.Balance(ctx, in, acct)
		if err != nil {
			t.Fatal(err)
		}
		return b.TestMinor
	}
	count := func(sql string, args ...any) int64 {
		t.Helper()
		var n int64
		if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}
	everything := func() int64 {
		return count(`SELECT COALESCE(sum(b.balance_minor), 0)::bigint FROM money_account_balances b JOIN money_accounts a ON a.id = b.account_id
			WHERE a.workspace_id = ANY($1) AND a.purpose <> 'partner' AND b.funding = 'test'`, []string{ws, ann, bob})
	}
	refund := func(planID, bookingID string, minor int64) (int, map[string]any, string) {
		return call(ownerSide, http.MethodPost, "/v1/workspaces/"+ws+"/plans/"+planID+"/bookings/"+bookingID+"/test-refund",
			map[string]any{"amount_minor": minor, "currency": "EUR"})
	}

	// The plan, split by item, every share paid, both items booked from the pot under the owner's yes.
	trip, items := plan("Concert and comedy", quartet, comedy)
	exec(`INSERT INTO plan_group_shares (plan_id, group_id, workspace_id, shared_by) VALUES ($1, $2, $3, 'owner')`, trip, group, ws)
	if _, err := store.LockPlan(ctx, ws, trip, owner); err != nil {
		t.Fatal(err)
	}
	if code, _, raw := call(ownerSide, http.MethodPost, "/v1/workspaces/"+ws+"/plans/"+trip+"/pot", map[string]any{
		"group_id": base64.RawURLEncoding.EncodeToString(group), "split": "by_item", "items": map[string][]string{
			items[quartet]: {profile[ann], profile[bob]}, items[comedy]: {profile[owner], profile[ann], profile[bob]}}}); code != http.StatusCreated {
		t.Fatalf("the owner opens the pot = %d %s", code, raw)
	}
	pay(owner, trip, 7_34)
	pay(ann, trip, 29_83)
	pay(bob, trip, 29_83)
	a, err := store.RequestPlanApproval(ctx, ws, juno, trip)
	if err != nil {
		t.Fatal(err)
	}
	w.approveSigned(t, a.ApprovalID)
	booked := map[string]string{}
	for _, ref := range []string{quartet, comedy} {
		b, err := store.BookPlanItemFor(ctx, ws, juno, trip, items[ref], []string{goer.ID})
		if err != nil || b.Status != economy.BookingBooked {
			t.Fatalf("booking %s = %+v %v", ref, b, err)
		}
		booked[ref] = b.ID
	}
	before := map[string]int64{owner: balance(ws, eur[owner]), ann: balance(ann, eur[ann]), bob: balance(bob, eur[bob]), "juno": balance(ws, w.payerAcct)}
	total0 := everything()

	// €10.01 of the comedy: €3.33 each, and the 2 cents the rounding leaves to the owner, recorded.
	code, out, raw := refund(trip, booked[comedy], 10_01)
	if code != http.StatusCreated || !strings.Contains(raw, `"to":"payers"`) || !strings.Contains(raw, `"remainder_minor":2`) {
		t.Fatalf("the comedy's refund = %d %s; want 201, back to the payers, 2 cents left to the owner", code, raw)
	}
	if got := len(out["refund"].(map[string]any)["returns"].([]any)); got != 3 {
		t.Fatalf("the comedy's refund went back to %d people; want 3", got)
	}
	if balance(ws, eur[owner]) != before[owner]+3_33+2 || balance(ann, eur[ann]) != before[ann]+3_33 || balance(bob, eur[bob]) != before[bob]+3_33 {
		t.Fatalf("the comedy's refund: owner %d, Ann %d, Bob %d; want €3.33 each and the 2 cents to the owner",
			balance(ws, eur[owner])-before[owner], balance(ann, eur[ann])-before[ann], balance(bob, eur[bob])-before[bob])
	}
	if n := count(`SELECT remainder_minor FROM service_refunds WHERE booking_id = $1`, booked[comedy]); n != 2 {
		t.Fatalf("the refund records %d cents left to the owner; want 2", n)
	}

	// €10.00 of the quartet: €5.00 each to Ann and Bob, who paid for it; nothing to the owner, who didn't.
	if code, _, raw := refund(trip, booked[quartet], 10_00); code != http.StatusCreated {
		t.Fatalf("the quartet's refund = %d %s", code, raw)
	}
	if balance(ws, eur[owner]) != before[owner]+3_35 || balance(ann, eur[ann]) != before[ann]+8_33 || balance(bob, eur[bob]) != before[bob]+8_33 {
		t.Fatal("the quartet's refund went to someone who did not pay for it, or not in their shares")
	}
	if n := count(`SELECT count(*) FROM service_refund_returns x JOIN service_refunds r ON r.id = x.refund_id WHERE r.booking_id = $1 AND x.user_id = $2`,
		booked[quartet], owner); n != 0 {
		t.Fatal("the owner, who did not pay for the quartet, was given part of its refund")
	}

	// Sent again, the same refund returns once; more than the rest of the quartet's price is refused.
	if code, _, raw := refund(trip, booked[quartet], 10_00); code != http.StatusOK || !strings.Contains(raw, `"replayed":true`) {
		t.Fatalf("the quartet's refund sent again = %d %s; want 200, replayed", code, raw)
	}
	if code, _, raw := refund(trip, booked[quartet], 35_01); code != http.StatusConflict {
		t.Fatalf("a refund of more than the quartet's €35.00 left = %d %s; want 409", code, raw)
	}
	if balance(ann, eur[ann]) != before[ann]+8_33 || count(`SELECT count(*) FROM money_entries WHERE kind = 'service_refund_return' AND workspace_id = $1`, ws) != 5 ||
		count(`SELECT count(*) FROM money_entries WHERE kind = 'service_refund' AND workspace_id = $1`, ws) != 2 {
		t.Fatal("a refund sent again moved money again")
	}

	// No money is created, the plan's account keeps nothing, and Juno's own account is untouched.
	var planAcct string
	if err := pool.QueryRow(ctx, `SELECT account_id FROM plan_pots WHERE plan_id = $1`, trip).Scan(&planAcct); err != nil {
		t.Fatal(err)
	}
	if everything() != total0+20_01 || balance(ws, planAcct) != 0 || balance(ws, w.payerAcct) != before["juno"] {
		t.Fatalf("money in the accounts went from %d to %d; want exactly the €20.01 refunded more, none kept in the plan's account", total0, everything())
	}

	// A receipt in the group for each return, drawn from Lens's record.
	var detail []byte
	if err := pool.QueryRow(ctx, `SELECT detail FROM chat_group_events WHERE group_id = $1 AND kind = $2 AND subject_id = $3 ORDER BY id LIMIT 1`,
		group, economy.PlanLineRefund, ann).Scan(&detail); err != nil {
		t.Fatalf("Ann has no refund receipt in the group: %v", err)
	}
	var line economy.ChatGroupPlanLine
	if err := json.Unmarshal(detail, &line); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM chat_group_events WHERE group_id = $1 AND kind = $2`, group, economy.PlanLineRefund); n != 5 ||
		line.Back == nil || line.Back.Minor != 3_33 || line.Refund == nil || line.Refund.Minor != 10_01 || line.ID != trip {
		t.Fatalf("the group has %d refund receipts, Ann's first %+v; want 5, hers €3.33 of the comedy's €10.01", n, line)
	}

	// A plan Juno booked from its own account alone: the refund comes back to Juno's account.
	if _, err := store.SetAgentRules(ctx, ws, juno, economy.AgentRules{Currency: "EUR", MaxPerPaymentMinor: 300_00, ApprovalAboveMinor: 100_00}); err != nil {
		t.Fatal(err)
	}
	solo, soloItems := plan("Comedy alone", comedy)
	b, err := store.BookPlanItemFor(ctx, ws, juno, solo, soloItems[comedy], []string{goer.ID})
	if err != nil || b.Status != economy.BookingBooked {
		t.Fatalf("booking the comedy alone = %+v %v", b, err)
	}
	junoWas, ownerWas := balance(ws, w.payerAcct), balance(ws, eur[owner])
	if code, _, raw := refund(solo, b.ID, 22_00); code != http.StatusCreated || !strings.Contains(raw, `"to":"agent"`) {
		t.Fatalf("the solo comedy's refund = %d %s; want 201, to the agent", code, raw)
	}
	if balance(ws, w.payerAcct) != junoWas+22_00 || balance(ws, eur[owner]) != ownerWas || balance(ann, eur[ann]) != before[ann]+8_33 {
		t.Fatal("the solo plan's refund did not come back to Juno's account alone")
	}
}
