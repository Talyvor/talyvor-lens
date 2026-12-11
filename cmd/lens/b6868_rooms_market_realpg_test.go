package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/areas"
	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/market"
	"github.com/talyvor/lens/internal/money"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/rooms"
	"github.com/talyvor/lens/internal/tenant"
)

// B68.68 — Rooms are on for every workspace, the marketplace is not: a Room's routes that publish a contribution, fork
// one, run a listing (on the room or on yourself) or award a prize reach the marketplace, so they answer 404 and post
// nothing — no listing, use, licence, journal entry or room message — while the caller's workspace does not have the
// Marketplace area, and work as before once the operator switches it on. So does a room payout, which pays the room's
// wallet out to its members unsigned until B68.69 signs it.
func TestB6868_RoomsReachTheMarketplaceOnlyWithIt(t *testing.T) {
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const owner, author, runner, payer = "ws-b6868-owner", "ws-b6868-author", "ws-b6868-runner", "ws-b6868-payer"
	for _, ws := range []string{owner, author, runner, payer} {
		if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix, synthetic, company) VALUES ($1, $1, $1, true, true)`, ws); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO lxc_balances (workspace_id, balance, cash_backed_ulxc) VALUES ($1, 2000000000, 2000000000)`, owner); err != nil {
		t.Fatal(err)
	}
	bank := economy.NewDualTokenStore(nil, pool, nil)
	store := rooms.NewStore(pool, 3000) // as Lens runs it: LENS_ROOM_MESSAGES unset
	store.SetMarket(market.NewStore(pool))
	store.SetKeys(tenant.NewStore(pool))
	bank.SetRoomBudgets(store)
	areaStore := areas.NewStore(pool)
	// The payer's room wallet holds pounds on the sandbox money layer, as B46.11's payouts do.
	pays := newB468Payer(t, pool, payer, "GBP", economy.OutsidePayee{Name: "Ada Lovelace", Country: "GB", SortCode: "200000", AccountNumber: "55779911"},
		func(s *economy.DualTokenStore, reg *partners.Registry) *money.Registry {
			return sandboxMoneyLayer(t, pool, s, reg)
		})

	model := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSONOK(w, http.StatusOK, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "Rooms that ship."}}}})
	})
	lens := chi.NewRouter()
	lens.Post("/v1/proxy/openai/*", model)
	var metered roomWalletMeter
	r := chi.NewRouter()
	r.Group(func(g chi.Router) {
		g.Use(areaGate(areaStore))
		mountRoomRoutes(g, store)
		mountAgentAccountRoutes(g, bank, tenant.NewStore(pool))
		mountRoomRunRoutes(g, store, lens, roomWalletProxy(model, model), &metered, bank)
		mountRoomPrizeRoutes(g, store, &metered, bank)
		mountMoneyEarningsRoutes(g, pays.store, store)
	})
	call := func(ws, method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer key-of-"+ws)
		req = req.WithContext(auth.WithAuthContext(req.Context(),
			&auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: "user-" + ws, Scopes: []string{auth.ScopeKeys}}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	must := func(want int, ws, method, path, body string) string {
		t.Helper()
		code, out := call(ws, method, path, body)
		if code != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, code, out, want)
		}
		return out
	}
	marketplace := func(on bool) {
		t.Helper()
		for _, ws := range []string{owner, author, runner} {
			if err := areaStore.Switch(ctx, ws, areas.Marketplace, on, "operator@talyvor.com"); err != nil {
				t.Fatal(err)
			}
		}
	}
	type posted struct{ listings, uses, licences, journal, messages int }
	count := func(roomID string) posted {
		t.Helper()
		var p posted
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM market_listings), (SELECT count(*) FROM market_uses),
			(SELECT count(*) FROM market_licences), (SELECT count(*) FROM market_journal_entries),
			(SELECT count(*) FROM room_messages WHERE room_id = $1)`, roomID).Scan(&p.listings, &p.uses, &p.licences, &p.journal, &p.messages); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Never switched on: the owner opens a Room with a budget, its members join, and a prize is posted.
	var room rooms.Detail
	_ = json.Unmarshal([]byte(must(http.StatusCreated, owner, http.MethodPost, "/v1/workspaces/"+owner+"/rooms",
		`{"title":"Launch copy","terms":{"spend_policy":"members_with_spend","default_price_usd_micros":100000}}`)), &room)
	wallet := room.Wallet.AgentID
	must(http.StatusOK, owner, http.MethodPost, "/v1/workspaces/"+owner+"/agents/"+wallet+"/fund", `{"amount_ulxc":100000000}`)
	must(http.StatusOK, owner, http.MethodPut, "/v1/workspaces/"+owner+"/agents/"+wallet+"/rules",
		`{"monthly_limit_ulxc":600000000,"max_per_request_ulxc":1000000000,"approval_above_ulxc":1000000000}`)
	for _, ws := range []string{author, runner} {
		must(http.StatusCreated, ws, http.MethodPost, "/v1/rooms/"+room.ID+"/join", `{"terms_version":1}`)
	}
	must(http.StatusOK, owner, http.MethodPatch, "/v1/rooms/"+room.ID+"/members/"+runner, `{"may_spend":true}`)
	var prize rooms.Prize
	_ = json.Unmarshal([]byte(must(http.StatusCreated, owner, http.MethodPost, "/v1/rooms/"+room.ID+"/prizes",
		`{"title":"Best tagline","amount_usd_micros":5000000,"deadline":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`)), &prize)

	const propose = `{"kind":"prompt","title":"Launch tagline","artifact":{"template":"A tagline for {{product}}.","model":"gpt-4o-mini"}}`
	before := count(room.ID)
	if code, body := call(author, http.MethodPost, "/v1/rooms/"+room.ID+"/contributions", propose); code != http.StatusNotFound {
		t.Fatalf("publishing a priced contribution without the marketplace = %d %s; want 404", code, body)
	}
	if after := count(room.ID); after != before {
		t.Fatalf("a refused contribution posted %+v; want %+v", after, before)
	}

	marketplace(true)
	var c rooms.Contribution
	_ = json.Unmarshal([]byte(must(http.StatusCreated, author, http.MethodPost, "/v1/rooms/"+room.ID+"/contributions", propose)), &c)

	// Switched off again: forking, running on the room, running on yourself and awarding the prize are each refused.
	marketplace(false)
	fork := "/v1/rooms/" + room.ID + "/contributions/" + c.ID + "/fork"
	run := "/v1/rooms/" + room.ID + "/runs"
	award := "/v1/rooms/" + room.ID + "/prizes/" + prize.ID + "/award"
	runOn := func(pay string) string {
		return `{"target":"` + c.ID + `","variables":{"product":"rooms"},"pay":"` + pay + `"}`
	}
	before = count(room.ID)
	for _, step := range []struct{ ws, path, body string }{
		{runner, fork, `{"title":"Shorter tagline","artifact":{"template":"Tagline: {{product}}.","model":"gpt-4o-mini"}}`},
		{runner, run, runOn("room")},
		{runner, run, runOn("self")},
		{owner, award, `{"contribution_id":"` + c.ID + `"}`},
	} {
		if code, body := call(step.ws, http.MethodPost, step.path, step.body); code != http.StatusNotFound {
			t.Fatalf("%s %s without the marketplace = %d %s; want 404", step.path, step.body, code, body)
		}
	}
	if after := count(room.ID); after != before || len(metered) != 0 {
		t.Fatalf("refused forks, runs and awards posted %+v (metered %v); want %+v", after, metered, before)
	}

	// Switched on, each works as it did before Rooms were on for everyone.
	marketplace(true)
	must(http.StatusCreated, runner, http.MethodPost, fork, `{"title":"Shorter tagline","artifact":{"template":"Tagline: {{product}}.","model":"gpt-4o-mini"}}`)
	must(http.StatusOK, runner, http.MethodPost, run, runOn("room"))
	must(http.StatusOK, runner, http.MethodPost, run, runOn("self"))
	must(http.StatusOK, owner, http.MethodPost, award, `{"contribution_id":"`+c.ID+`"}`)
	if after := count(room.ID); after.listings != before.listings+1 || after.uses != before.uses+3 || after.licences != before.licences+1 {
		t.Fatalf("with the marketplace on, the fork, two runs and the award posted %+v after %+v; want a listing, three uses and a licence", after, before)
	}

	const later = `{"code":"ROOM_MESSAGES_LATER","error":"Messages in Rooms come with encrypted groups."}`
	if code, body := call(runner, http.MethodPost, "/v1/rooms/"+room.ID+"/messages", `{"body":"hello"}`); code != http.StatusForbidden ||
		strings.TrimSpace(body) != later {
		t.Fatalf("a room message post = %d %s; want 403 %s", code, body, later)
	}

	// A room payout: the payer's Room, its wallet the payer's pounds, split equally with the author.
	const payRoom = "room_b6868_payout"
	for _, q := range []string{
		`INSERT INTO rooms (id, owner_workspace_id, title, wallet_agent_id) VALUES ('` + payRoom + `', '` + payer + `', 'B68.68', '` + pays.acct.AgentID + `')`,
		`INSERT INTO room_terms (room_id, version, split_rule, remix_share_bps, default_price_usd_micros, spend_policy) VALUES ('` + payRoom + `', 1, 'equal', 0, 0, 'owner_only')`,
		`INSERT INTO room_members (room_id, workspace_id, role, terms_version, joined_at) VALUES
			('` + payRoom + `', '` + payer + `', 'owner', 1, now() - interval '1 minute'), ('` + payRoom + `', '` + author + `', 'member', 1, now())`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	b4611Verify(t, pays.store, payer, "Pat Payer")
	b4611Verify(t, pays.store, author, "Ann Author")
	payout := func() (int, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/rooms/"+payRoom+"/payouts", strings.NewReader(`{"amount_minor":1000,"currency":"GBP"}`))
		req.Header.Set("Idempotency-Key", "b6868-payout")
		req = req.WithContext(auth.WithAuthContext(req.Context(),
			&auth.AuthContext{WorkspaceID: payer, AuthMethod: auth.MethodJWT, UserID: "user-" + payer, Scopes: []string{auth.ScopeKeys}}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	paidOut := func() (payouts, entries int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM money_earnings_payouts WHERE workspace_id = $1),
			(SELECT count(*) FROM money_entries WHERE workspace_id = $1 AND idempotency_key LIKE 'earnings_payout%')`, payer).Scan(&payouts, &entries); err != nil {
			t.Fatal(err)
		}
		return payouts, entries
	}
	if code, body := payout(); code != http.StatusNotFound {
		t.Fatalf("a room payout without the marketplace = %d %s; want 404", code, body)
	}
	if payouts, entries := paidOut(); payouts != 0 || entries != 0 {
		t.Fatalf("a refused room payout wrote %d earnings payouts and %d money entries; want none", payouts, entries)
	}
	if err := areaStore.Switch(ctx, payer, areas.Marketplace, true, "operator@talyvor.com"); err != nil {
		t.Fatal(err)
	}
	if code, body := payout(); code != http.StatusOK {
		t.Fatalf("a room payout with the marketplace = %d %s; want 200", code, body)
	}
	if payouts, entries := paidOut(); payouts != 2 || entries == 0 {
		t.Fatalf("with the marketplace on, the room payout wrote %d earnings payouts and %d money entries; want one per member and their postings", payouts, entries)
	}
}
