package approvalchat

import (
	"encoding/json"
	"strings"
	"testing"
)

// B68.65 — a receipt reads the same in Slack, Teams and Discord: the agent, the payee, the amount and one link that
// opens it in Talyvor, and nothing anyone could press to send a decision back. Slack's links are <url|words>, which
// its escaping breaks; Teams and Discord render [words](url), so their brackets become round.
func TestReceiptMessage(t *testing.T) {
	r := Receipt{EntryID: "mle_1", Agent: "researcher", To: "Fly.io <!channel> [x](https://evil.example)", Amount: "GBP 12.34",
		URL: "https://app.talyvor.com/agents/agt_1"}
	for _, kind := range []string{Slack, Teams, Discord} {
		raw, err := json.Marshal(receiptMessage(kind, r))
		if err != nil {
			t.Fatal(err)
		}
		s := string(raw)
		if !strings.Contains(s, "Payment made") || !strings.Contains(s, "researcher paid Fly.io") || !strings.Contains(s, "GBP 12.34") ||
			strings.Count(s, r.URL) != 1 {
			t.Errorf("%s receipt = %s", kind, s)
		}
		if strings.Contains(s, "<!channel>") || (kind != Slack && strings.Contains(s, "](")) || strings.Contains(s, "action_id") || strings.Contains(s, "Action.Submit") {
			t.Errorf("%s receipt carries a mention, a hidden link or an action: %s", kind, s)
		}
	}
}
