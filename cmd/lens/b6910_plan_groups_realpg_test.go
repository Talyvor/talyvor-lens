package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/envelope"
	"github.com/talyvor/lens/internal/mcp"
	"github.com/talyvor/lens/internal/mlskeys/mlskeystest"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/tenant"
)

// B69.10 — a plan in a group, shown to its members, locked by the owner. Ada (the chat's admin), Bob and Dan share a
// chat with Scout, Ada's agent; Carol is in no chat. Ada's other agent Nova is in none either.
//   - Scout shares its plan into the chat with its own key (plan_share_to_group). Nova can't share into a chat it is not
//     in, Scout can't share Nova's plan, nor into a chat it is not in.
//   - Bob and Dan read the plan: its items, prices, the service each comes from, the total and each person's price; never
//     a reference, the booked flight's code, its traveller, the workspace or anyone's account. Carol's device, in no
//     chat, reads 404; so does a plan not shared there.
//   - Only Ada locks it: Bob and Scout's key are 403, another workspace 404. Locked, its items don't change (409) and the
//     chat reads it locked until the earliest chosen price's hold. A search that quotes the same prices keeps it locked,
//     and so does Nova's; Scout's that quotes the stay at another price unlocks it, with a line naming the stay, was and now.
func TestB6910_APlanInAGroupShownToItsMembersLockedByTheOwner(t *testing.T) {
	t.Parallel()
	c := newB6837Group(t, "ws-b6910-groups")
	ctx := context.Background()
	ring, err := envelope.NewKeyring(bytes.Repeat([]byte{5}, envelope.KEKLen))
	if err != nil {
		t.Fatal(err)
	}
	c.store.SetChatAgentKeyring(ring)
	c.store.SetTravellerKeyring(ring)
	c.store.SetServiceDoors(partners.NewServiceDoors("", ""))
	c.r.Group(func(authed chi.Router) {
		authed.Use(workspaceIsolationMiddleware)
		mountAgentPlanRoutes(authed, c.store)
		mountPlanGroupRoutes(authed, c.store)
	})
	carolDev := newB6821Device(c.carol)
	c.firstDevice(c.carol, carolDev)
	for i, added := range []*b6821Device{c.bobDev, c.danDev} {
		if code, out := c.add(c.ada, c.adaDev, uint64(i), 0, added); code != http.StatusCreated {
			t.Fatalf("Ada adds a member = %d %v", code, out)
		}
	}

	tools := mcp.New(c.pool, nil, nil, nil, nil, "test")
	tools.SetAgentBank(c.store)
	tools.SetThreads(c.store)
	agent := func(name string) (string, string) {
		t.Helper()
		a, err := c.store.CreateAgent(ctx, c.ws, name, c.ada)
		if err != nil {
			t.Fatal(err)
		}
		_, key, err := tenant.NewStore(c.pool).CreateAPIKey(ctx, c.ws, name+"'s own", []string{"proxy"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.store.AttachAgentKey(ctx, c.ws, a.ID, key.ID); err != nil {
			t.Fatal(err)
		}
		// The search ability at Sandbox, as the owner's signed grant (B69.1) leaves it.
		if _, err := c.pool.Exec(ctx, `INSERT INTO agent_services (workspace_id, agent_id, provider_id, abilities, limit_minor, currency)
			VALUES ($1, $2, 'sandbox', ARRAY['search'], 90000, 'EUR')`, c.ws, a.ID); err != nil {
			t.Fatal(err)
		}
		return a.ID, key.ID
	}
	scout, scoutKey := agent("Scout")
	nova, novaKey := agent("Nova")
	code, body := c.raw(c.ada, http.MethodPost, c.path+"/agents", `{"device_id":"`+c.adaDev.id+`","agent_id":"`+scout+`"}`)
	var ready economy.ChatAgentAdd
	if err := json.Unmarshal([]byte(body), &ready); err != nil || code != http.StatusCreated {
		t.Fatalf("Ada makes Scout ready to add = %d %s", code, body)
	}
	kp := b6839KeyPackage(t, ready.KeyPackage)
	if code, out := c.post(c.ada, c.adaDev, mlskeystest.Commit(c.group, 2, 0, [][]byte{kp}, nil, nil), mlskeystest.Welcome(kp)); code != http.StatusCreated {
		t.Fatalf("Ada adds Scout = %d %v", code, out)
	}

	// Scout's plan: the harbour stay and the quartet chosen, the comedy an option, the evening flight booked for Juno.
	day := time.Now().UTC().AddDate(0, 0, 20)
	ymd, stamp := day.Format("2006-01-02"), day.Format("20060102")
	stayQuery := partners.ServiceQuery{Kind: "stays", Where: "Lisbon", FromDate: ymd, ToDate: day.AddDate(0, 0, 2).Format("2006-01-02"), People: 3, Currency: "EUR"}
	search := func(agentID string, q partners.ServiceQuery) {
		t.Helper()
		if _, err := c.store.SearchService(ctx, c.ws, agentID, "sandbox", q); err != nil {
			t.Fatal(err)
		}
	}
	search(scout, stayQuery)
	search(scout, partners.ServiceQuery{Kind: "events", FromDate: ymd, People: 3, Currency: "EUR"})
	search(scout, partners.ServiceQuery{Kind: "flights", FromDate: ymd, People: 1, Currency: "EUR"})
	plan, err := c.store.CreatePlan(ctx, c.ws, scout, "Lisbon for three", 3)
	if err != nil {
		t.Fatal(err)
	}
	harbour, quartet, comedy, flight := "test_stay-harbour_"+stamp, "test_event-quartet_"+stamp, "test_event-comedy_"+stamp, "test_flight-evening_"+stamp
	items := map[string]string{}
	for ref, state := range map[string]string{harbour: economy.PlanItemChosen, quartet: economy.PlanItemChosen, comedy: economy.PlanItemOption, flight: economy.PlanItemChosen} {
		_, it, err := c.store.AddPlanOption(ctx, c.ws, scout, plan.ID, "sandbox", ref, state)
		if err != nil {
			t.Fatal(err)
		}
		items[ref] = it.ID
	}
	juno, err := c.store.AddTraveller(ctx, c.ws, economy.TravellerInput{GivenNames: "Juno", Surname: "Marchetti"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.pool.Exec(ctx, `INSERT INTO service_bookings (id, workspace_id, agent_id, plan_id, plan_item_id, provider_id, service_name, ref,
			kind, title, amount_minor, currency, idempotency_key, status, booking_code, paid, traveller_ids)
		VALUES ('sbk_b6910', $1, $2, $3, $4, 'sandbox', 'Sandbox test service', $5, 'flights', 'Evening flight', 6400, 'EUR', 'b6910',
			'booked', 'BKB6910SECRET', true, ARRAY[$6])`, c.ws, scout, plan.ID, items[flight], flight, juno.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.pool.Exec(ctx, `UPDATE plan_items SET state = 'booked' WHERE id = $1`, items[flight]); err != nil {
		t.Fatal(err)
	}
	novaPlan, err := c.store.CreatePlan(ctx, c.ws, nova, "Nova's own", 1)
	if err != nil {
		t.Fatal(err)
	}

	// Sharing: only the agent's own plans, only into a chat it and Ada are both in.
	share := func(key, planID string, group []byte) (string, bool) {
		t.Helper()
		text, isErr, err := tools.CallAgentChatTool(ctx, c.ws, key, "plan_share_to_group", json.RawMessage(`{"plan":"`+planID+`","group":"`+b6821b64(group)+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		return text, isErr
	}
	if text, isErr := share(novaKey, novaPlan.ID, c.group); !isErr || !strings.Contains(text, "both in") {
		t.Fatalf("Nova shares into a chat it is not in = %q; want refused", text)
	}
	if text, isErr := share(scoutKey, novaPlan.ID, c.group); !isErr || !strings.Contains(text, "another agent's") {
		t.Fatalf("Scout shares Nova's plan = %q; want refused", text)
	}
	if text, isErr := share(scoutKey, plan.ID, []byte("talyvor-chat-nowhere")); !isErr || !strings.Contains(text, "both in") {
		t.Fatalf("Scout shares into a chat it is not in = %q; want refused", text)
	}
	if text, isErr := share(scoutKey, plan.ID, c.group); isErr || !strings.Contains(text, `"shared"`) {
		t.Fatalf("Scout shares its plan into the chat = %q; want shared", text)
	}

	// The members read it; never a reference, the booking's code, its traveller, the workspace or an account.
	planPath := c.path + "/plans/" + plan.ID + "?device_id="
	read := func(user string, d *b6821Device) (int, string, economy.GroupPlan) {
		t.Helper()
		code, raw := c.raw(user, http.MethodGet, planPath+url.QueryEscape(d.id), "")
		var g economy.GroupPlan
		_ = json.Unmarshal([]byte(raw), &g)
		return code, raw, g
	}
	code, raw, got := read(c.bob, c.bobDev)
	if code != http.StatusOK || got.Title != "Lisbon for three" || len(got.Items) != 4 || got.Agent.Name != "Scout" || got.Agent.OwnerName != "Ada" ||
		got.Locked != nil || len(got.Totals) != 1 || got.Totals[0].EachPersonMinor != economy.EachPerson(got.Totals[0].TotalMinor, 3) {
		t.Fatalf("Bob reads the plan = %d %s", code, raw)
	}
	for _, it := range got.Items {
		if it.Service != "Sandbox test service" && !strings.Contains(raw, `"service":"`) {
			t.Fatalf("an item reads no service: %s", raw)
		}
		if it.Price == nil || it.Price.Currency != "EUR" {
			t.Fatalf("an item reads no full price: %s", raw)
		}
	}
	for _, never := range []string{harbour, quartet, flight, "BKB6910SECRET", "Juno", "Marchetti", juno.ID, "sbk_b6910", c.ws, c.ada, scout,
		`"ref"`, "paid", "balance", "traveller", "booking_code"} {
		if strings.Contains(raw, never) {
			t.Fatalf("Bob's read of the plan shows %q: %s", never, raw)
		}
	}
	if code, _, _ := read(c.dan, c.danDev); code != http.StatusOK {
		t.Fatalf("Dan reads the plan = %d", code)
	}
	if code, list := c.call(c.dan, http.MethodGet, c.path+"/plans?device_id="+url.QueryEscape(c.danDev.id), ""); code != http.StatusOK || len(list["plans"].([]any)) != 1 {
		t.Fatalf("Dan reads the chat's plans = %d %v; want the one", code, list)
	}
	if code, raw, _ := read(c.carol, carolDev); code != http.StatusNotFound || strings.Contains(raw, "Lisbon") {
		t.Fatalf("Carol, in no chat, reads the plan = %d %s; want 404", code, raw)
	}
	if code, out := c.call(c.carol, http.MethodGet, c.path+"/plans?device_id="+url.QueryEscape(carolDev.id), ""); code != http.StatusNotFound {
		t.Fatalf("Carol reads the chat's plans = %d %v; want 404", code, out)
	}
	if code, _ := c.call(c.bob, http.MethodGet, c.path+"/plans/"+novaPlan.ID+"?device_id="+url.QueryEscape(c.bobDev.id), ""); code != http.StatusNotFound {
		t.Fatalf("Bob reads a plan not shared there = %d; want 404", code)
	}

	// Only Ada locks it.
	ada := &auth.AuthContext{WorkspaceID: c.ws, AuthMethod: auth.MethodJWT, UserID: c.ada, Scopes: []string{auth.ScopeKeys}}
	lock := "/v1/workspaces/" + c.ws + "/plans/" + plan.ID + "/lock"
	if code, out := c.call(c.bob, http.MethodPost, lock, ""); code != http.StatusForbidden {
		t.Fatalf("Bob locks Ada's plan = %d %v; want 403", code, out)
	}
	if code, out := c.as(&auth.AuthContext{WorkspaceID: c.ws, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: scoutKey}, http.MethodPost, lock, ""); code != http.StatusForbidden {
		t.Fatalf("Scout's key locks the plan = %d %v; want 403", code, out)
	}
	other := &auth.AuthContext{WorkspaceID: "ws-b6910-other", AuthMethod: auth.MethodJWT, UserID: "user-eve", Scopes: []string{auth.ScopeKeys}}
	if code, out := c.as(other, http.MethodPost, "/v1/workspaces/ws-b6910-other/plans/"+plan.ID+"/lock", ""); code != http.StatusNotFound {
		t.Fatalf("another workspace locks the plan = %d %v; want 404", code, out)
	}
	if code, out := c.as(ada, http.MethodPost, lock, ""); code != http.StatusOK || out["locked"] == nil {
		t.Fatalf("Ada locks the plan = %d %v", code, out)
	}
	_, raw, got = read(c.bob, c.bobDev)
	var stayHold time.Time
	for _, it := range got.Items {
		if it.Kind == "stays" && it.HoldsUntil != nil {
			stayHold = *it.HoldsUntil
		}
	}
	if got.Locked == nil || !got.Locked.Until.Equal(stayHold) {
		t.Fatalf("Bob reads the locked plan: %s; want locked until the stay's hold %v", raw, stayHold)
	}
	if _, err := c.store.SetPlanItemState(ctx, c.ws, plan.ID, items[comedy], economy.PlanItemChosen); err != economy.ErrPlanLocked {
		t.Fatalf("Ada chooses an item of the locked plan: %v; want ErrPlanLocked", err)
	}
	if code, out := c.as(ada, http.MethodDelete, "/v1/workspaces/"+c.ws+"/plans/"+plan.ID+"/items/"+items[comedy], ""); code != http.StatusConflict {
		t.Fatalf("Ada removes an item of the locked plan = %d %v; want 409", code, out)
	}
	if _, _, err := c.store.AddPlanOption(ctx, c.ws, scout, plan.ID, "sandbox", "test_event-quartet_"+stamp, economy.PlanItemOption); err != economy.ErrPlanLocked {
		t.Fatalf("Scout adds to the locked plan: %v; want ErrPlanLocked", err)
	}

	// The same prices quoted again keep it locked; the stay quoted for three nights unlocks it, with a line.
	search(scout, stayQuery)
	if _, _, got := read(c.bob, c.bobDev); got.Locked == nil {
		t.Fatal("the same prices quoted again unlocked the plan")
	}
	stayQuery.ToDate = day.AddDate(0, 0, 3).Format("2006-01-02")
	search(nova, stayQuery) // another agent's search touches none of Scout's plans
	if _, _, got := read(c.bob, c.bobDev); got.Locked == nil {
		t.Fatal("Nova's search unlocked Scout's plan")
	}
	search(scout, stayQuery)
	if _, raw, got := read(c.bob, c.bobDev); got.Locked != nil {
		t.Fatalf("the stay quoted at another price left the plan locked: %s", raw)
	}
	code, events := c.call(c.bob, http.MethodGet, c.path+"/events?device_id="+url.QueryEscape(c.bobDev.id), "")
	var lines []string
	var changed map[string]any
	for _, e := range events["events"].([]any) {
		e := e.(map[string]any)
		if p, ok := e["plan"].(map[string]any); ok && p["id"] == plan.ID {
			lines = append(lines, e["kind"].(string))
			if e["kind"] == "plan_unlocked" {
				changed = p
			}
		}
	}
	if code != http.StatusOK || strings.Join(lines, ",") != "plan_shared,plan_locked,plan_unlocked" || changed["why"] != economy.PlanUnlockedPriceChanged ||
		!strings.HasPrefix(changed["item"].(string), "Harbour Rooms") || changed["was"].(map[string]any)["amount_minor"] != float64(28400) ||
		changed["now"].(map[string]any)["amount_minor"] != float64(42600) {
		t.Fatalf("the chat's plan lines = %d %v (%v); want shared, locked, unlocked naming the stay 284.00 → 426.00", code, lines, changed)
	}

	// Locked again, it ends by itself once the stay's price no longer holds.
	if code, out := c.as(ada, http.MethodPost, lock, ""); code != http.StatusOK || out["locked"] == nil {
		t.Fatalf("Ada locks the plan again = %d %v", code, out)
	}
	if _, err := c.pool.Exec(ctx, `UPDATE plans SET locked_until = now() - interval '1 second' WHERE id = $1`, plan.ID); err != nil {
		t.Fatal(err)
	}
	if _, raw, got := read(c.bob, c.bobDev); got.Locked != nil {
		t.Fatalf("a lock past its hold still reads locked: %s", raw)
	}
}
