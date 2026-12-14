package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/billing"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/market"
)

// B68.62 — a listing shared in a chat resolves to Lens's record of it, never the message's words; a reference Lens
// never gave out is refused; reading the card runs and bills nothing; hiring from it is the marketplace's use, run
// once; and an agent in the chat hires only as itself, inside its owner's rules, never for another member.
func TestB6862_ShareAndHireAListingInAChat(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const seller, sharer, member = "ws-b6862-seller", "ws-b6862-sharer", "ws-b6862-member"
	if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix) VALUES ($1, 'Chart Makers', $1)`, seller); err != nil {
		t.Fatal(err)
	}
	stripeFake := &marketStripe{}
	store := market.NewStore(pool)
	bank := economy.NewDualTokenStore(nil, pool, nil)
	svc := billing.New(pool, bank, stripeFake, "whsec_test").WithMarketBill(stripeFake, "price_market", "talyvor_marketplace_use", store)
	called := 0
	lens := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"done"}}]}`))
	})
	r := chi.NewRouter()
	r.Group(func(g chi.Router) {
		g.Use(workspaceIsolationMiddleware)
		mountMarketRoutes(g, store)
		mountMarketUseRoutes(g, store, lens, svc, bank)
		mountMarketChatShareRoutes(g, store, lens, svc, bank)
	})
	call := func(who *auth.AuthContext, method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tlv_x")
		req = req.WithContext(auth.WithAuthContext(req.Context(), who))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	person := func(ws, user string) *auth.AuthContext {
		return &auth.AuthContext{WorkspaceID: ws, AuthMethod: auth.MethodJWT, UserID: user, Scopes: []string{auth.ScopeKeys}}
	}
	publish := func(body string) string {
		t.Helper()
		code, out := call(person(seller, "s"), http.MethodPost, "/v1/workspaces/"+seller+"/marketplace/listings", body)
		var l market.Listing
		if err := json.Unmarshal([]byte(out), &l); err != nil || code != http.StatusCreated {
			t.Fatalf("publish = %d %s", code, out)
		}
		return l.ID
	}
	skill := publish(`{"kind":"skill","title":"Charts","description":"Draws a chart.","price_per_use_ulxc":20000,"artifact":{"instructions":"Chart it.","model":"gpt-5-mini"}}`)
	prompt := publish(`{"kind":"prompt","title":"A prompt","artifact":{"template":"Say {{x}}."}}`)
	uses := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM market_uses WHERE listing_id = $1`, skill).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// A person shares the skill: a reference, and the card drawn from the listing.
	code, out := call(person(sharer, "ann"), http.MethodPost, "/v1/workspaces/"+sharer+"/marketplace/shares", `{"listing_id":"`+skill+`"}`)
	var shared market.ChatCard
	if err := json.Unmarshal([]byte(out), &shared); err != nil || code != http.StatusCreated || !regexp.MustCompile(`^mls_[0-9a-f]{32}$`).MatchString(shared.Ref) {
		t.Fatalf("share the skill = %d %s", code, out)
	}
	if code, out := call(person(sharer, "ann"), http.MethodPost, "/v1/workspaces/"+sharer+"/marketplace/shares", `{"listing_id":"`+prompt+`"}`); code != http.StatusBadRequest {
		t.Errorf("share a prompt = %d %s, want 400: only an agent or a skill", code, out)
	}

	// Another member of the chat reads the card: Lens's record of the listing, as their own workspace sees it.
	code, out = call(person(member, "bo"), http.MethodGet, "/v1/workspaces/"+member+"/marketplace/shares/"+shared.Ref, "")
	var card market.ChatCard
	if err := json.Unmarshal([]byte(out), &card); err != nil || code != http.StatusOK {
		t.Fatalf("read the card = %d %s", code, out)
	}
	if card.ListingID != skill || card.Kind != "skill" || card.Title != "Charts" || card.Description != "Draws a chart." ||
		card.BuiltBy.WorkspaceID != seller || card.BuiltBy.Name != "Chart Makers" || card.PricePerUseULXC != 20000 || card.Reviews.Count != 0 {
		t.Errorf("the card = %+v, want the skill's own record built by Chart Makers", card)
	}

	// A reference Lens never gave out draws nothing and hires nothing: one shaped like a real one, and a bare listing id.
	for _, forged := range []string{"mls_" + strings.Repeat("0", 32), skill} {
		if code, out := call(person(member, "bo"), http.MethodGet, "/v1/workspaces/"+member+"/marketplace/shares/"+forged, ""); code != http.StatusNotFound {
			t.Errorf("read forged %q = %d %s, want 404", forged, code, out)
		}
		if code, out := call(person(member, "bo"), http.MethodPost, "/v1/workspaces/"+member+"/marketplace/shares/"+forged+"/use", `{"input":"x"}`); code != http.StatusNotFound {
			t.Errorf("hire from forged %q = %d %s, want 404", forged, code, out)
		}
	}
	if called != 0 || uses() != 0 || len(stripeFake.events) != 0 {
		t.Fatalf("sharing and reading ran the model %d times, recorded %d uses, billed %d; want nothing", called, uses(), len(stripeFake.events))
	}

	// The member hires from the card: the marketplace's use, run once and billed once, on the member's workspace.
	code, out = call(person(member, "bo"), http.MethodPost, "/v1/workspaces/"+member+"/marketplace/shares/"+shared.Ref+"/use", `{"input":"Q3 by region"}`)
	if code != http.StatusOK || called != 1 || uses() != 1 || len(stripeFake.events) != 1 {
		t.Fatalf("hire from the card = %d %s (model called %d, %d uses, %d billed), want one use", code, out, called, uses(), len(stripeFake.events))
	}
	var buyer string
	if err := pool.QueryRow(ctx, `SELECT buyer_workspace_id FROM market_uses WHERE listing_id = $1`, skill).Scan(&buyer); err != nil || buyer != member {
		t.Errorf("the use's buyer = %q (%v), want %q", buyer, err, member)
	}

	// An agent in the chat, of the sharer's workspace, shares the skill and hires only as itself, under its owner's rules.
	agent, err := bank.CreateAgent(ctx, sharer, "scout", "ann")
	if err != nil {
		t.Fatal(err)
	}
	if err := bank.AttachAgentKey(ctx, sharer, agent.ID, "key-scout"); err != nil {
		t.Fatal(err)
	}
	if _, err := bank.SetAgentRules(ctx, sharer, agent.ID, economy.AgentRules{AllowedListings: []string{prompt}}); err != nil {
		t.Fatal(err)
	}
	key := &auth.AuthContext{WorkspaceID: sharer, AuthMethod: auth.MethodWorkspaceKey, APIKeyID: "key-scout", Scopes: []string{auth.ScopeProxy}}
	code, out = call(key, http.MethodPost, "/v1/workspaces/"+sharer+"/marketplace/shares", `{"listing_id":"`+skill+`"}`)
	var byAgent market.ChatCard
	if err := json.Unmarshal([]byte(out), &byAgent); err != nil || code != http.StatusCreated {
		t.Fatalf("the agent shares the skill = %d %s", code, out)
	}
	var sharedBy string
	if err := pool.QueryRow(ctx, `SELECT shared_by FROM market_chat_shares WHERE ref = $1`, byAgent.Ref).Scan(&sharedBy); err != nil || sharedBy != "agent:"+agent.ID {
		t.Errorf("the agent's share was by %q (%v), want agent:%s", sharedBy, err, agent.ID)
	}
	if code, out := call(key, http.MethodPost, "/v1/workspaces/"+member+"/marketplace/shares/"+byAgent.Ref+"/use", `{"input":"x"}`); code != http.StatusForbidden {
		t.Errorf("the agent hires for another member's workspace = %d %s, want 403", code, out)
	}
	if code, out := call(key, http.MethodPost, "/v1/workspaces/"+sharer+"/marketplace/shares/"+byAgent.Ref+"/use", `{"input":"x"}`); code != http.StatusForbidden || !strings.Contains(out, "may not use the marketplace listing") {
		t.Errorf("the agent hires a listing its owner's rules leave out = %d %s, want 403", code, out)
	}
	if called != 1 || uses() != 1 || len(stripeFake.events) != 1 {
		t.Errorf("after the agent's refusals: model called %d, %d uses, %d billed; want still 1, 1, 1", called, uses(), len(stripeFake.events))
	}
}
