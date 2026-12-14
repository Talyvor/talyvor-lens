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
	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/tenant"
)

// B69.11 on real Postgres — the plan's pot. The owner, Ann and Bob share a group with Juno, the owner's agent, whose
// plan is a string quartet (€45.00) and a comedy night (€22.00): €67.00, split equally €22.34, €22.33 and €22.33 in
// member order. Juno's rules ask the owner above €20.00, and Juno holds €500.00 of its own.
//   - A paid share is held in the payer's own account, not moved: the owner's and Juno's accounts don't change. A share
//     paid again moves nothing more. Unsigned, nothing moves. The split changes only before anyone has paid.
//   - The owner's signed plan approval books nothing while a share is unpaid; once all are held, the first booking
//     moves every share once to the plan's own account, and the plan's bookings pay from there, never from Juno's €500.
//   - Booked in full, the pot is settled. Cancelled after one booking, what is left goes back to each payer rounded down,
//     the remainder to the owner, and no money is created. An unbooked plan cancelled, or past its prices' hold time,
//     releases every hold in full.
//   - Another workspace's owner reads 404, Juno's own key is 403, and Carol, in no group, reads 404.
func TestB6911_ThePlansPotHeldUntilTheOwnersYes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newB621World(t, "ws-b6911")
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

	// The people: the owner signs in to the workspace with the phone's key; Ann and Bob each to their own account,
	// holding €200.00 with a phone key of their own. The owner's account holds €200.00 too.
	const ann, bob, carol, owner = "ws-b6911-ann", "ws-b6911-bob", "ws-b6911-carol", "owner"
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
	eur[ws] = company
	topUp(ws, company)
	for person, name := range map[string]string{ann: "Ann Archer", bob: "Bob Baker", carol: "Carol Clark"} {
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
	// The group, in member order: the owner, Ann, Bob. Carol is in no group.
	group := []byte("talyvor-b6911-group")
	exec(`INSERT INTO chat_groups (group_id) VALUES ($1)`, group)
	profile := map[string]string{}
	for i, u := range []string{owner, ann, bob, carol} {
		profile[u] = "cp_b6911_" + strings.TrimPrefix(u, "ws-b6911-")
		exec(`INSERT INTO chat_profiles (id, user_id, workspace_id, handle, handle_key, name) VALUES ($1, $2, $2, $3, $3, $4)`,
			profile[u], u, "b6911_"+strings.TrimPrefix(u, "ws-b6911-"), strings.ToUpper(u[:1])+strings.TrimPrefix(u, "ws-b6911-")[1:])
		if u != carol {
			exec(`INSERT INTO chat_group_roles (group_id, user_id, role, joined_at) VALUES ($1, $2, 'member', now() + make_interval(secs => $3))`, group, u, i)
		}
	}

	for _, q := range []partners.ServiceQuery{{Kind: "events", FromDate: time.Now().UTC().AddDate(0, 0, 20).Format(time.DateOnly), People: 1, Currency: "EUR"}} {
		if _, err := store.SearchService(ctx, ws, juno, "sandbox", q); err != nil {
			t.Fatal(err)
		}
	}
	stamp := time.Now().UTC().AddDate(0, 0, 20).Format("20060102")
	quartet, comedy := "test_event-quartet_"+stamp, "test_event-comedy_"+stamp // €45.00, €22.00
	// plan makes a locked plan of the quartet and the comedy, shared into the group.
	plan := func(title string) (string, map[string]string) {
		t.Helper()
		p, err := store.CreatePlan(ctx, ws, juno, title, 3)
		if err != nil {
			t.Fatal(err)
		}
		items := map[string]string{}
		for _, ref := range []string{quartet, comedy} {
			_, it, err := store.AddPlanOption(ctx, ws, juno, p.ID, "sandbox", ref, economy.PlanItemChosen)
			if err != nil {
				t.Fatal(err)
			}
			items[ref] = it.ID
		}
		exec(`INSERT INTO plan_group_shares (plan_id, group_id, workspace_id, shared_by) VALUES ($1, $2, $3, 'owner')`, p.ID, group, ws)
		if _, err := store.LockPlan(ctx, ws, p.ID, owner); err != nil {
			t.Fatal(err)
		}
		return p.ID, items
	}

	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(workspaceIsolationMiddleware)
		mountPlanPotRoutes(authed, store)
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
	person := func(u string) *auth.AuthContext {
		if u == owner {
			return &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: owner}
		}
		return &auth.AuthContext{WorkspaceID: u, AuthMethod: auth.MethodJWT, UserID: u}
	}
	payerWS := func(u string) string {
		if u == owner {
			return ws
		}
		return u
	}
	groupPath := "/v1/chat/groups/" + base64.RawURLEncoding.EncodeToString(group) + "/plans/"
	// pay has u pay their share of planID's pot, signed when signed is true.
	pay := func(u, planID string, minor int64, signed bool) (int, string) {
		t.Helper()
		body := map[string]any{"amount_minor": minor, "currency": "EUR"}
		code, ch, raw := call(person(u), http.MethodPost, groupPath+planID+"/pot/challenge", body)
		if code != http.StatusOK {
			return code, raw
		}
		if signed {
			body["assertion"] = sign(keys[payerWS(u)], "dev_"+payerWS(u), ch["challenge"].(string))
		}
		code, _, raw = call(person(u), http.MethodPost, groupPath+planID+"/pot/pay", body)
		return code, raw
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
	// everything is what every account the pot touches holds, partners aside: money moves between them, never appears.
	everything := func() int64 {
		return count(`SELECT COALESCE(sum(b.balance_minor), 0)::bigint FROM money_account_balances b JOIN money_accounts a ON a.id = b.account_id
			WHERE a.workspace_id = ANY($1) AND a.purpose <> 'partner' AND b.funding = 'test'`, []string{ws, ann, bob, carol})
	}
	book := func(planID, itemID string) (economy.ServiceBooking, error) {
		return store.BookPlanItemFor(ctx, ws, juno, planID, itemID, []string{goer.ID})
	}
	approve := func(planID string) {
		t.Helper()
		a, err := store.RequestPlanApproval(ctx, ws, juno, planID)
		if err != nil || a.Plan.TotalMinor != 67_00 {
			t.Fatalf("Juno asks for the plan = %+v %v", a, err)
		}
		w.approveSigned(t, a.ApprovalID)
	}
	start := map[string]int64{ws: balance(ws, eur[ws]), ann: balance(ann, eur[ann]), bob: balance(bob, eur[bob]), "juno": balance(ws, w.payerAcct)}
	total0 := everything()

	// Only the owner opens a pot: Juno's own key 403, another workspace 404.
	trip, items := plan("Concert and comedy")
	potPath := "/v1/workspaces/" + ws + "/plans/" + trip + "/pot"
	_, junoKey, err := tenant.NewStore(pool).CreateAPIKey(ctx, ws, "Juno's own", []string{"proxy"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, ws, juno, junoKey.ID); err != nil {
		t.Fatal(err)
	}
	open := map[string]any{"group_id": base64.RawURLEncoding.EncodeToString(group), "split": "equal"}
	if code, _, raw := call(&auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: junoKey.ID}, http.MethodPost, potPath, open); code != http.StatusForbidden {
		t.Fatalf("Juno's key opens the pot = %d %s; want 403", code, raw)
	}
	if code, _, raw := call(w.otherOwner, http.MethodPost, "/v1/workspaces/"+w.other+"/plans/"+trip+"/pot", open); code != http.StatusNotFound {
		t.Fatalf("another workspace opens the pot = %d %s; want 404", code, raw)
	}
	code, out, raw := call(ownerSide, http.MethodPost, potPath, open)
	if code != http.StatusCreated {
		t.Fatalf("the owner opens the pot = %d %s", code, raw)
	}
	shares := func(out map[string]any) map[string]int64 {
		got := map[string]int64{}
		for _, s := range out["shares"].([]any) {
			s := s.(map[string]any)
			got[s["person"].(string)] = int64(s["amount_minor"].(float64))
		}
		return got
	}
	if got := shares(out); out["total_minor"] != float64(67_00) || got[profile[owner]] != 22_34 || got[profile[ann]] != 22_33 || got[profile[bob]] != 22_33 {
		t.Fatalf("the equal split = %s; want €22.34 for the owner, first in member order, and €22.33 each for Ann and Bob", raw)
	}

	// The split changes before anyone has paid: by item, and custom only when it adds up to the total.
	byItem := map[string]any{"split": "by_item", "items": map[string][]string{items[quartet]: {profile[bob], profile[ann]},
		items[comedy]: {profile[owner], profile[ann], profile[bob]}}}
	if code, out, raw := call(ownerSide, http.MethodPut, potPath+"/split", byItem); code != http.StatusOK || shares(out)[profile[owner]] != 7_34 ||
		shares(out)[profile[ann]] != 29_83 || shares(out)[profile[bob]] != 29_83 {
		t.Fatalf("split by item = %d %s; want the owner €7.34 (the comedy), Ann and Bob €29.83 each", code, raw)
	}
	if code, _, raw := call(ownerSide, http.MethodPut, potPath+"/split", map[string]any{"split": "custom",
		"amounts": map[string]int64{profile[owner]: 30_00, profile[ann]: 20_00, profile[bob]: 16_99}}); code != http.StatusBadRequest {
		t.Fatalf("a custom split €1 short = %d %s; want 400", code, raw)
	}
	if code, _, raw := call(ownerSide, http.MethodPut, potPath+"/split", map[string]any{"split": "equal"}); code != http.StatusOK {
		t.Fatalf("back to equal = %d %s", code, raw)
	}

	// The group reads it; Carol, in no group, doesn't. Never a balance.
	if code, _, raw := call(person(ann), http.MethodGet, groupPath+trip+"/pot", nil); code != http.StatusOK || strings.Contains(raw, "balance") ||
		strings.Contains(raw, eur[ann]) || strings.Contains(raw, ws) {
		t.Fatalf("Ann reads the pot = %d %s", code, raw)
	}
	if code, _, raw := call(person(carol), http.MethodGet, groupPath+trip+"/pot", nil); code != http.StatusNotFound {
		t.Fatalf("Carol reads the pot = %d %s; want 404", code, raw)
	}
	if code, raw := pay(carol, trip, 22_33, true); code != http.StatusNotFound {
		t.Fatalf("Carol pays into the pot = %d %s; want 404", code, raw)
	}

	// Ann's share is held in her own account, not moved; paid again, nothing more moves. Unsigned, Bob moves nothing.
	if code, raw := pay(ann, trip, 22_34, true); code != http.StatusBadRequest {
		t.Fatalf("Ann pays another amount = %d %s; want 400", code, raw)
	}
	if code, raw := pay(ann, trip, 22_33, true); code != http.StatusCreated {
		t.Fatalf("Ann pays her share = %d %s", code, raw)
	}
	potID := out["id"].(string)
	annHold := ""
	if err := pool.QueryRow(ctx, `SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'hold' AND partner_account_ref = $2`,
		ann, "plan_pot:"+potID).Scan(&annHold); err != nil {
		t.Fatalf("Ann's share has no hold in her own workspace: %v", err)
	}
	if balance(ann, eur[ann]) != start[ann]-22_33 || balance(ann, annHold) != 22_33 || balance(ws, eur[ws]) != start[ws] || balance(ws, w.payerAcct) != start["juno"] {
		t.Fatal("Ann's share moved somewhere other than a hold in her own account")
	}
	if n := count(`SELECT count(*) FROM money_postings p JOIN money_entries e ON e.id = p.entry_id WHERE e.kind = 'plan_share_hold'
		AND p.account_id IN (SELECT id FROM money_accounts WHERE workspace_id <> $1)`, ann); n != 0 {
		t.Fatalf("Ann's hold posted to %d accounts outside her own workspace", n)
	}
	if code, raw := pay(ann, trip, 22_33, true); code != http.StatusOK || !strings.Contains(raw, `"replayed":true`) {
		t.Fatalf("Ann pays her share again = %d %s; want 200, replayed", code, raw)
	}
	if balance(ann, eur[ann]) != start[ann]-22_33 || count(`SELECT count(*) FROM money_entries WHERE workspace_id = $1 AND kind = 'plan_share_hold'`, ann) != 1 {
		t.Fatal("a share paid twice moved twice")
	}
	if code, raw := pay(bob, trip, 22_33, false); code == http.StatusCreated || code == http.StatusOK || balance(bob, eur[bob]) != start[bob] {
		t.Fatalf("Bob's unsigned share = %d %s; want refused, nothing moved", code, raw)
	}
	if code, _, raw := call(ownerSide, http.MethodPut, potPath+"/split", byItem); code != http.StatusConflict {
		t.Fatalf("a split changed after Ann paid = %d %s; want 409", code, raw)
	}

	// The owner's yes books nothing while a share is unpaid; once all are held, it moves every share once and books.
	approve(trip)
	if b, err := book(trip, items[quartet]); !errors.Is(err, economy.ErrPlanPotUnpaid) || b.Status == economy.BookingBooked {
		t.Fatalf("booking with Bob's and the owner's shares unpaid = %+v %v; want ErrPlanPotUnpaid", b, err)
	}
	if balance(ann, annHold) != 22_33 || count(`SELECT count(*) FROM money_entries WHERE kind = 'plan_share_payment'`) != 0 {
		t.Fatal("a share moved before every share was held")
	}
	if code, raw := pay(bob, trip, 22_33, true); code != http.StatusCreated {
		t.Fatalf("Bob pays = %d %s", code, raw)
	}
	if code, raw := pay(owner, trip, 22_34, true); code != http.StatusCreated {
		t.Fatalf("the owner pays = %d %s", code, raw)
	}
	for _, ref := range []string{quartet, comedy, quartet} { // the quartet asked again books and moves nothing more
		if b, err := book(trip, items[ref]); err != nil || b.Status != economy.BookingBooked {
			t.Fatalf("booking %s under the owner's yes = %+v %v", ref, b, err)
		}
	}
	var planAcct, status, why string
	if err := pool.QueryRow(ctx, `SELECT account_id, status, closed_why FROM plan_pots WHERE id = $1`, potID).Scan(&planAcct, &status, &why); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM money_entries WHERE kind = 'plan_share_payment' AND idempotency_key LIKE $1`, "plan_share_move:"+potID+":%"); n != 3 {
		t.Fatalf("the owner's yes moved %d shares; want each of the 3 once", n)
	}
	if status != economy.PlanPotSettled || why != economy.PlanPotBooked || balance(ws, planAcct) != 0 || balance(ann, annHold) != 0 {
		t.Fatalf("the booked plan's pot is %s (%s), its account holds %d; want settled, booked, empty", status, why, balance(ws, planAcct))
	}
	if balance(ws, w.payerAcct) != start["juno"] || count(`SELECT count(*) FROM service_bookings WHERE plan_id = $1 AND paid_from_pot = $2 AND paid`, trip, planAcct) != 2 {
		t.Fatal("the plan's bookings paid from somewhere other than its pot")
	}
	if everything() != total0-67_00 {
		t.Fatalf("money in the accounts went from %d to %d; want only the €67.00 the service was paid gone", total0, everything())
	}

	// Cancelled after one booking, what is left goes back rounded down, the remainder to the owner; nothing is created.
	half, halfItems := plan("Concert only, then cancelled")
	halfPath := "/v1/workspaces/" + ws + "/plans/" + half + "/pot"
	if code, _, raw := call(ownerSide, http.MethodPost, halfPath, open); code != http.StatusCreated {
		t.Fatalf("the owner opens the second pot = %d %s", code, raw)
	}
	before := map[string]int64{ws: balance(ws, eur[ws]), ann: balance(ann, eur[ann]), bob: balance(bob, eur[bob])}
	for u, minor := range map[string]int64{owner: 22_34, ann: 22_33, bob: 22_33} {
		if code, raw := pay(u, half, minor, true); code != http.StatusCreated {
			t.Fatalf("%s pays = %d %s", u, code, raw)
		}
	}
	approve(half)
	if b, err := book(half, halfItems[quartet]); err != nil || b.Status != economy.BookingBooked {
		t.Fatalf("booking the quartet = %+v %v", b, err)
	}
	mid := everything()
	if code, _, raw := call(ownerSide, http.MethodPost, halfPath+"/cancel", nil); code != http.StatusOK || !strings.Contains(raw, `"closed_why":"cancelled"`) {
		t.Fatalf("the owner cancels = %d %s", code, raw)
	}
	// €22.00 left of €67.00: floor(2200 × 2234 ÷ 6700) = 733, floor(2200 × 2233 ÷ 6700) = 733 each, and 1 cent left.
	if balance(ann, eur[ann]) != before[ann]-22_33+7_33 || balance(bob, eur[bob]) != before[bob]-22_33+7_33 ||
		balance(ws, eur[ws]) != before[ws]-22_34+7_33+1 || everything() != mid {
		t.Fatalf("the return: Ann %d, Bob %d, owner %d; want each €7.33 back and the owner the 1 cent left, nothing created",
			balance(ann, eur[ann])-before[ann], balance(bob, eur[bob])-before[bob], balance(ws, eur[ws])-before[ws])
	}
	if n := count(`SELECT remainder_minor FROM plan_pots WHERE plan_id = $1`, half); n != 1 {
		t.Fatalf("the pot records %d cents of remainder; want 1", n)
	}

	// An unbooked plan cancelled, or past its prices' hold time, releases every hold in full.
	for _, lapse := range []bool{false, true} {
		p, _ := plan("Never booked")
		if code, _, raw := call(ownerSide, http.MethodPost, "/v1/workspaces/"+ws+"/plans/"+p+"/pot", open); code != http.StatusCreated {
			t.Fatalf("open = %d %s", code, raw)
		}
		was := balance(ann, eur[ann])
		if code, raw := pay(ann, p, 22_33, true); code != http.StatusCreated || balance(ann, eur[ann]) != was-22_33 {
			t.Fatalf("Ann pays = %d %s", code, raw)
		}
		if lapse {
			exec(`UPDATE plan_pots SET holds_until = now() - interval '1 second' WHERE plan_id = $1`, p)
			if code, raw := pay(bob, p, 22_33, true); code != http.StatusConflict {
				t.Fatalf("Bob pays a lapsed pot = %d %s; want 409", code, raw)
			}
			if n, err := store.ReleaseLapsedPlanPots(ctx); err != nil || n != 1 {
				t.Fatalf("the sweep released %d pots: %v; want 1", n, err)
			}
		} else if code, _, raw := call(ownerSide, http.MethodPost, "/v1/workspaces/"+ws+"/plans/"+p+"/pot/cancel", nil); code != http.StatusOK {
			t.Fatalf("cancel = %d %s", code, raw)
		}
		if balance(ann, eur[ann]) != was || count(`SELECT count(*) FROM plan_pots WHERE plan_id = $1 AND status = 'released'`, p) != 1 {
			t.Fatalf("lapsed %v: Ann's hold was not released in full", lapse)
		}
	}
}
