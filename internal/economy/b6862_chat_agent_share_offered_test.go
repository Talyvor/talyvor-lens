package economy

import "testing"

// B68.62 — an agent in a chat is offered market_share only on a turn its owner asked, never market_use: it shares a
// listing and hires nothing in a chat.
func TestB6862_ChatOffersMarketShareToTheOwnerOnly(t *testing.T) {
	tools := []ChatAgentTool{{Name: "market_share", Kind: ToolWrites}, {Name: "market_use", Kind: ToolMoves}}
	offered := func(byOwner bool) map[string]bool {
		got := map[string]bool{}
		for _, t := range chatAgentOffered(tools, byOwner) {
			got[t.Name] = true
		}
		return got
	}
	if got := offered(true); !got["market_share"] || got["market_use"] {
		t.Errorf("the owner's turn is offered %v, want market_share and never market_use", got)
	}
	if got := offered(false); len(got) != 0 {
		t.Errorf("a member's turn is offered %v, want neither", got)
	}
}
