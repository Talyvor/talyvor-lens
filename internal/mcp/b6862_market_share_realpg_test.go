package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/market"
)

// B68.62 — an agent shares a skill for a chat with market_share: a reference Lens gave out, recorded as shared by the
// agent, whose card is the skill's own record; sharing it uses and bills nothing.
func TestB6862_AnAgentSharesASkillForAChat(t *testing.T) {
	pool := savingsTestPool(t)
	ctx := context.Background()
	const seller, owner = "ws-b6862-seller", "ws-b6862-owner"
	for _, ws := range []string{seller, owner} {
		if _, err := pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix) VALUES ($1, $1, $1)`, ws); err != nil {
			t.Fatal(err)
		}
	}
	store := market.NewStore(pool)
	bank := economy.NewDualTokenStore(nil, pool, nil)
	skill, err := store.Publish(ctx, seller, market.Draft{Kind: "skill", Title: "Charts", Visibility: "public",
		Artifact: json.RawMessage(`{"instructions":"Chart it.","model":"claude-haiku-4-5"}`)})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := bank.CreateAgent(ctx, owner, "scout", "owner-"+owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := bank.AttachAgentKey(ctx, owner, agent.ID, "key-scout"); err != nil {
		t.Fatal(err)
	}
	srv := newServer(pool, nil, nil, nil, nil, "test")
	srv.SetAreas(everyArea{})
	srv.SetAgentBank(bank)
	srv.SetMarket(store, marketTestDeps{agents: bank})

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"market_share","arguments":{"listing_id":"` + skill.ID + `"}}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{APIKeyID: "key-scout", WorkspaceID: owner}))
	w := httptest.NewRecorder()
	srv.HandleRPC(w, req)
	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Result.IsError || len(resp.Result.Content) == 0 {
		t.Fatalf("market_share = %s", w.Body.String())
	}
	var card market.ChatCard
	if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &card); err != nil || card.ListingID != skill.ID || card.Title != "Charts" {
		t.Fatalf("market_share answered %s, want the skill's card", resp.Result.Content[0].Text)
	}
	var sharedBy string
	var uses int
	if err := pool.QueryRow(ctx, `SELECT shared_by, (SELECT count(*) FROM market_uses) FROM market_chat_shares WHERE ref = $1`, card.Ref).Scan(&sharedBy, &uses); err != nil ||
		sharedBy != "agent:"+agent.ID || uses != 0 {
		t.Errorf("the share was by %q with %d uses (%v), want agent:%s and none", sharedBy, uses, err, agent.ID)
	}
}
