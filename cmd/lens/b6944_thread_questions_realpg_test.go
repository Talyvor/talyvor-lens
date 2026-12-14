package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/tenant"
	"github.com/talyvor/lens/internal/workspace"
)

// B69.44 — the agent's three questions in its thread, through the real auth middleware: the thread shows them as one
// item with nothing chosen; the owner answers one, the thread keeps the choice and the answer reaches the agent as its
// owner's message; an answer is given once; an agent's own key gets 403 and another workspace's owner 404 — each
// asserted on agent_thread_questions and agent_thread_messages.
func TestB6944_TheOwnerAnswersTheAgentsQuestionsAndTheThreadKeepsTheChoice(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	ctx := context.Background()
	const ws, other = "ws-b6944", "ws-b6944-other"
	wsm := workspace.New(pool)
	for _, id := range []string{ws, other} {
		if err := wsm.RegisterWorkspace(ctx, workspace.Workspace{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	store := economy.NewDualTokenStore(nil, pool, nil)
	am := auth.NewManager("", key, auth.New(pool), tenant.NewStore(pool)).WithRoles(wsm)
	var replies []string
	r := chi.NewRouter()
	r.Group(func(authed chi.Router) {
		authed.Use(auth.AuthMiddleware(auth.New(pool), am))
		authed.Use(workspaceIsolationMiddleware)
		mountAgentAccountRoutes(authed, store, tenant.NewStore(pool))
		mountAgentThreadRoutes(authed, store, func(_, _, messageID string) { replies = append(replies, messageID) })
	})
	call := func(token, method, path, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	owner, err := auth.GenerateToken(ws, ws, provisionScopes, key, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	otherOwner, err := auth.GenerateToken(other, other, provisionScopes, key, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	a, err := store.CreateAgent(ctx, ws, "Juno", "owner")
	if err != nil {
		t.Fatal(err)
	}
	thread := "/v1/workspaces/" + ws + "/agents/" + a.ID

	// The agent asks its three questions.
	asked, err := store.AskOwner(ctx, ws, a.ID, []economy.ThreadQuestionIn{
		{Label: "Dates", Answers: []string{"Fri 4 to Sun 6 Dec", "Fri 11 to Sun 13 Dec"}},
		{Label: "Who", Answers: []string{"Just me", "Two of us", "Four of us"}},
		{Label: "Budget", Answers: []string{"Up to €600", "Up to €1,000"}},
	})
	if err != nil || len(asked.Questions) != 3 {
		t.Fatalf("AskOwner = %+v, %v", asked, err)
	}
	questionsItem := func(page map[string]any) map[string]any {
		t.Helper()
		items, _ := page["items"].([]any)
		for _, it := range items {
			if m := it.(map[string]any); m["kind"] == economy.ThreadItemQuestions {
				return m["questions"].(map[string]any)
			}
		}
		t.Fatalf("the thread %v has no questions item", page)
		return nil
	}
	code, page := call(owner, http.MethodGet, thread+"/thread", "")
	qs := questionsItem(page)["questions"].([]any)
	if code != http.StatusOK || len(qs) != 3 || qs[0].(map[string]any)["label"] != "Dates" || qs[0].(map[string]any)["chosen"] != nil {
		t.Fatalf("the thread = %d %v, want the three questions with nothing chosen", code, page)
	}
	dates := asked.Questions[0].ID
	answer := thread + "/questions/" + dates + "/answer"

	// An agent's own key cannot answer; another workspace's owner finds no such agent.
	_, k := call(owner, http.MethodPost, thread+"/keys", `{"name":"Juno's key"}`)
	agentToken, _ := k["key"].(string)
	if agentToken == "" {
		t.Fatalf("issue the agent's key: %v", k)
	}
	if code, _ := call(agentToken, http.MethodPost, answer, `{"answer":1}`); code != http.StatusForbidden {
		t.Fatalf("the agent's key answers = %d, want 403", code)
	}
	if code, _ := call(otherOwner, http.MethodPost, "/v1/workspaces/"+other+"/agents/"+a.ID+"/questions/"+dates+"/answer", `{"answer":1}`); code != http.StatusNotFound {
		t.Fatalf("another workspace's owner answers = %d, want 404", code)
	}
	if code, _ := call(owner, http.MethodPost, answer, `{"answer":2}`); code != http.StatusBadRequest {
		t.Fatalf("an answer that is not one of the two = %d, want 400", code)
	}
	var chosen int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_thread_questions WHERE chosen IS NOT NULL`).Scan(&chosen); err != nil || chosen != 0 {
		t.Fatalf("%d questions answered by the refused calls (%v), want 0", chosen, err)
	}

	// The owner answers Dates: the thread keeps the choice, and the agent reads it as its owner's message.
	code, out := call(owner, http.MethodPost, answer, `{"answer":1}`)
	msg, _ := out["message"].(map[string]any)
	if code != http.StatusOK || msg["author"] != economy.ThreadOwner || msg["body"] != "Dates: Fri 11 to Sun 13 Dec" {
		t.Fatalf("the owner answers = %d %v", code, out)
	}
	var body string
	if err := pool.QueryRow(ctx, `SELECT q.chosen, m.body FROM agent_thread_questions q JOIN agent_thread_messages m ON m.id = q.message_id
		WHERE q.id::text = $1 AND m.author = 'owner' AND m.agent_id = $2`, dates, a.ID).Scan(&chosen, &body); err != nil || chosen != 1 ||
		body != "Dates: Fri 11 to Sun 13 Dec" {
		t.Fatalf("the kept answer = %d %q (%v), want the second date as the owner's message", chosen, body, err)
	}
	if len(replies) != 1 || replies[0] != msg["id"] {
		t.Fatalf("reply turns started = %v, want one for the answer's message", replies)
	}
	if since, err := store.ThreadSince(ctx, ws, a.ID, "", 10); err != nil || len(since.Messages) != 1 || since.Messages[0].Body != "Dates: Fri 11 to Sun 13 Dec" {
		t.Fatalf("the agent reads %+v (%v), want its owner's answer", since.Messages, err)
	}
	if code, _ := call(owner, http.MethodPost, answer, `{"answer":0}`); code != http.StatusConflict {
		t.Fatalf("answering Dates again = %d, want 409", code)
	}

	// The record: Dates shows the second answer chosen; Who and Budget wait.
	_, page = call(owner, http.MethodGet, thread+"/thread", "")
	qs = questionsItem(page)["questions"].([]any)
	if c, ok := qs[0].(map[string]any)["chosen"].(float64); !ok || c != 1 || qs[1].(map[string]any)["chosen"] != nil || qs[2].(map[string]any)["chosen"] != nil {
		t.Fatalf("the thread's questions after the answer = %v, want Dates on its second answer and the others open", qs)
	}
}
