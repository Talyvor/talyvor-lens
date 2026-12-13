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
)

// B69.44 — ask_owner, from an agent's own key: up to three questions, each a short label and two to five short
// answers, kept in its own thread as one item with nothing chosen; more than three, one answer, a long label or the
// same answer twice is refused and nothing is kept; a key-shaped string in a label is cut.
func TestB6944_AnAgentAsksItsOwnerThreeQuestions(t *testing.T) {
	pool := savingsTestPool(t)
	ctx := context.Background()
	const ws = "ws-b6944-mcp"
	store := economy.NewDualTokenStore(nil, pool, nil)
	srv := newServer(pool, nil, nil, nil, nil, "test")
	srv.SetAgentBank(store)
	srv.SetThreads(store)
	juno, err := store.CreateAgent(ctx, ws, "Juno", "owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AttachAgentKey(ctx, ws, juno.ID, "key-b6944-juno"); err != nil {
		t.Fatal(err)
	}
	call := func(args string) (text string, isError bool) {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_owner","arguments":` + args + `}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{APIKeyID: "key-b6944-juno", WorkspaceID: ws}))
		w := httptest.NewRecorder()
		srv.HandleRPC(w, req)
		var rpc struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &rpc); err != nil || len(rpc.Result.Content) != 1 {
			t.Fatalf("ask_owner answered %s", w.Body.String())
		}
		return rpc.Result.Content[0].Text, rpc.Result.IsError
	}
	q := func(label string, answers ...string) string {
		b, _ := json.Marshal(map[string]any{"label": label, "answers": answers})
		return string(b)
	}
	for name, args := range map[string]string{
		"four questions":       `{"questions":[` + q("A", "1", "2") + `,` + q("B", "1", "2") + `,` + q("C", "1", "2") + `,` + q("D", "1", "2") + `]}`,
		"no question":          `{"questions":[]}`,
		"one answer":           `{"questions":[` + q("Dates", "4 to 6 Dec") + `]}`,
		"six answers":          `{"questions":[` + q("Who", "1", "2", "3", "4", "5", "6") + `]}`,
		"a label of 41":        `{"questions":[` + q(strings.Repeat("x", economy.QuestionTextMax+1), "1", "2") + `]}`,
		"the same answer":      `{"questions":[` + q("Budget", "Up to €600", " up to €600 ") + `]}`,
		"an answer of nothing": `{"questions":[` + q("Budget", "Up to €600", "\n\t") + `]}`,
	} {
		if text, isError := call(args); !isError {
			t.Fatalf("%s = %q, want a refusal", name, text)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_thread_questions WHERE workspace_id = $1`, ws).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d questions kept after the refusals (%v), want 0", n, err)
	}

	text, isError := call(`{"questions":[` + q("Dates", "Fri 4 to Sun 6 Dec", "Fri 11 to Sun 13 Dec") + `,` +
		q("Who", "Just me", "Two of us", "Four of us") + `,` + q("Budget sk-ant-api03-abcdefghijklmnopqrstuv", "Up to €600", "Up to €1,000") + `]}`)
	var asked economy.ThreadQuestions
	if err := json.Unmarshal([]byte(text), &asked); isError || err != nil || asked.ID == "" || len(asked.Questions) != 3 {
		t.Fatalf("ask_owner = %q (%v)", text, err)
	}
	if got := asked.Questions[1]; got.Label != "Who" || len(got.Answers) != 3 || got.Chosen != nil {
		t.Fatalf("the second question = %+v, want Who with three answers and nothing chosen", got)
	}
	if strings.Contains(text, "sk-ant") {
		t.Fatalf("a key-shaped string reached the thread: %q", text)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_thread_questions q JOIN agent_thread_asks a ON a.id = q.ask_id
		WHERE q.workspace_id = $1 AND a.agent_id = $2 AND q.chosen IS NULL`, ws, juno.ID).Scan(&n); err != nil || n != 3 {
		t.Fatalf("%d unanswered questions kept in Juno's thread (%v), want 3", n, err)
	}
}
