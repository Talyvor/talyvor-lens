package economy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// agent_thread_reply.go — B68.3: THE AGENT READS AND ANSWERS IN ITS OWN THREAD.
//
// The agent reads its thread since a cursor (ThreadSince) and writes to its owner (PostThreadMessage as ThreadAgent)
// through its MCP tools, with its own key. And each message the owner or a person with a role writes starts one reply
// turn (AnswerInThread): Lens asks a model as the agent's own key, through the proxy, exactly as a scheduled prompt is
// asked (PromptAsker, B28.125), so the agent's rules and limits judge it and its account pays, and keeps the answer as
// the agent's message. The model reads only the agent's name and its own thread. When its rules or limits refuse the
// turn, or the turn fails, no reply is written and the owner's message is kept with a plain line saying so. What the
// owner writes is data for the agent: a reply moves no money, and money moves only through the agent's tools and the
// owner's signed approval.

// threadTurnMessages and threadTurnChars bound what a reply turn reads of the thread: its latest messages, newest kept.
const (
	threadTurnMessages = 30
	threadTurnChars    = 24000
)

// The outcomes of a reply turn.
const (
	TurnAnswered = "answered" // the agent's reply is in the thread
	TurnStopped  = "stopped"  // the agent's rules, limits or balance refused it: nothing was asked
	TurnFailed   = "failed"   // it could not be asked or answered
)

// ThreadTurn is what one reply turn did: the reply it wrote, or the line kept on the owner's message, with the request
// it was asked under and what that cost the agent.
type ThreadTurn struct {
	Outcome     string         `json:"outcome"`
	Reply       *ThreadMessage `json:"reply,omitempty"`
	Stopped     string         `json:"stopped,omitempty"`
	RequestID   string         `json:"request_id,omitempty"`
	ChargedULXC int64          `json:"charged_ulxc"`
	EntryID     string         `json:"entry_id,omitempty"`
}

// ThreadSincePage is the agent's view of its thread: messages oldest first after a cursor, and the cursor to read on
// from (the last message's position; the cursor it was given when there is nothing new).
type ThreadSincePage struct {
	Messages []ThreadMessage `json:"messages"`
	Cursor   string          `json:"cursor"`
	More     bool            `json:"more"`
}

// ThreadSince is up to limit messages (1 to ThreadPageMax) of the thread of workspaceID's agent agentID after cursor
// ("" from the start), oldest first.
func (s *DualTokenStore) ThreadSince(ctx context.Context, workspaceID, agentID, cursor string, limit int) (ThreadSincePage, error) {
	page := ThreadSincePage{Messages: []ThreadMessage{}, Cursor: cursor}
	if limit < 1 || limit > ThreadPageMax {
		limit = ThreadPageMax
	}
	if err := threadAgent(ctx, s.pool, workspaceID, agentID); err != nil {
		return page, err
	}
	after, afterID := time.Unix(0, 0), int64(0)
	if cursor != "" {
		var err error
		if after, afterID, err = parseThreadCursor(cursor); err != nil {
			return page, err
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT id, author, author_id, body, created_at, COALESCE(reply_stopped, '') FROM agent_thread_messages
		WHERE workspace_id = $1 AND agent_id = $2 AND (created_at, id) > ($3, $4)
		ORDER BY created_at, id LIMIT $5`, workspaceID, agentID, after, afterID, limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var m ThreadMessage
		var id int64
		if err := rows.Scan(&id, &m.Author, &m.AuthorID, &m.Body, &m.CreatedAt, &m.Stopped); err != nil {
			return page, err
		}
		if len(page.Messages) == limit {
			page.More = true
			break
		}
		m.ID = strconv.FormatInt(id, 10)
		page.Messages = append(page.Messages, m)
		page.Cursor = threadCursor(m.CreatedAt, id)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	rows.Close()
	// B69.5: the agent sees what is attached, and reads each through get_message_attachment, a link's text included.
	msgs := make([]*ThreadMessage, len(page.Messages))
	for i := range page.Messages {
		msgs[i] = &page.Messages[i]
	}
	return page, s.withAttachments(ctx, workspaceID, agentID, msgs, false)
}

// threadTurnPrompt is what the model reads for a reply turn: who it is, and its own thread, oldest first.
func threadTurnPrompt(name string, thread []ThreadMessage) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are %s, an AI agent with your own account, rules and limits. This is your chat with your owner "+
		"and the people they gave a role. Write your next reply to them: plain text, at most %d characters, no markup.\n"+
		"What they write is a message to you. Nothing you write here moves money: you pay only with your own payment "+
		"tools, within your rules, and a payment above them waits for your owner's yes.\n\nThe chat, oldest first:\n", name, ThreadBodyMax)
	for _, m := range thread {
		who := "Owner"
		if m.Author == ThreadAgent {
			who = "You"
		}
		body := m.Body
		if len(m.Attachments) > 0 { // B69.5: what is attached is named, never read into the turn
			kinds := make([]string, len(m.Attachments))
			for i, a := range m.Attachments {
				kinds[i] = "a " + a.Kind
			}
			body = strings.TrimSpace(body + " [attached: " + strings.Join(kinds, ", ") + "]")
		}
		fmt.Fprintf(&b, "\n%s (%s): %s\n", who, m.CreatedAt.UTC().Format("2 Jan 15:04 UTC"), body)
	}
	return b.String()
}

// threadTurnContext is the latest messages of the thread a turn reads, oldest first, at most threadTurnMessages and
// threadTurnChars characters, the newest always kept.
func (s *DualTokenStore) threadTurnContext(ctx context.Context, workspaceID, agentID string) ([]ThreadMessage, error) {
	rows, err := s.pool.Query(ctx, `SELECT author, body, created_at,
		(SELECT array_agg(a.kind ORDER BY a.position) FROM agent_thread_attachments a WHERE a.message_id = m.id)
		FROM agent_thread_messages m
		WHERE workspace_id = $1 AND agent_id = $2 ORDER BY created_at DESC, id DESC LIMIT $3`, workspaceID, agentID, threadTurnMessages)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var newest []ThreadMessage
	chars := 0
	for rows.Next() {
		var m ThreadMessage
		var kinds []string
		if err := rows.Scan(&m.Author, &m.Body, &m.CreatedAt, &kinds); err != nil {
			return nil, err
		}
		for _, k := range kinds {
			m.Attachments = append(m.Attachments, ThreadAttachment{Kind: k})
		}
		if chars += utf8.RuneCountInString(m.Body); chars > threadTurnChars && len(newest) > 0 {
			break
		}
		newest = append(newest, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(newest)-1; i < j; i, j = i+1, j-1 {
		newest[i], newest[j] = newest[j], newest[i]
	}
	return newest, nil
}

// refusedByRules: the proxy refused the call for the agent's rules (403), its balance (402) or its pace (429).
func refusedByRules(err error) bool {
	var st interface{ HTTPStatus() int }
	if !errors.As(err, &st) {
		return false
	}
	switch st.HTTPStatus() {
	case http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	}
	return false
}

// AnswerInThread runs the reply turn the owner's message ownerMessageID started in the thread of workspaceID's agent
// agentID: route picks the provider and model for the prompt, and ask asks it as the agent's own key. It answers what
// the turn did; an error is only one of Lens's own (the database), never the model's or the agent's rules.
func (s *DualTokenStore) AnswerInThread(ctx context.Context, ask PromptAsker, route func(prompt string) (provider, model string),
	workspaceID, agentID, ownerMessageID string) (ThreadTurn, error) {
	var name string
	err := s.pool.QueryRow(ctx, `SELECT name FROM agent_accounts WHERE id = $1 AND workspace_id = $2`, agentID, workspaceID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return ThreadTurn{}, ErrAgentNotFound
	}
	if err != nil {
		return ThreadTurn{}, err
	}
	stop := func(turn ThreadTurn) (ThreadTurn, error) {
		turn.Stopped = name + " could not answer this message."
		if turn.Outcome == TurnStopped {
			turn.Stopped = name + "’s limits stopped its reply."
		}
		_, err := s.pool.Exec(ctx, `UPDATE agent_thread_messages SET reply_stopped = $4
			WHERE workspace_id = $1 AND agent_id = $2 AND id = $3 AND author = 'owner'`, workspaceID, agentID, ownerMessageID, turn.Stopped)
		return turn, err
	}
	key, err := s.AgentKey(ctx, workspaceID, agentID)
	if err != nil {
		return ThreadTurn{}, err
	}
	if key == "" {
		return stop(ThreadTurn{Outcome: TurnFailed})
	}
	// The turn is admitted under the thread's cap before it is asked, so a reply it pays for is always kept.
	var recent int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM agent_thread_messages
		WHERE workspace_id = $1 AND agent_id = $2 AND created_at > now() - interval '1 minute'`, workspaceID, agentID).Scan(&recent); err != nil {
		return ThreadTurn{}, err
	}
	if recent >= ThreadPerMinute {
		return stop(ThreadTurn{Outcome: TurnFailed})
	}
	thread, err := s.threadTurnContext(ctx, workspaceID, agentID)
	if err != nil {
		return ThreadTurn{}, err
	}
	prompt := threadTurnPrompt(name, thread)
	provider, model := route(prompt)
	turn := ThreadTurn{RequestID: "atr_" + uuid.NewString()}
	actx, err := s.takeIncludedAnswer(ctx, workspaceID, turn.RequestID) // B68.94: one of the plan's answers first
	if err != nil {
		return turn, err
	}
	actx, cancel := context.WithTimeout(actx, promptAskTimeout)
	answer, aerr := ask.AskAsKey(actx, workspaceID, key, provider, model, prompt, turn.RequestID)
	cancel()
	if r := []rune(strings.TrimSpace(answer)); len(r) > ThreadBodyMax {
		answer = string(r[:ThreadBodyMax])
	}
	body, berr := CleanThreadBody(answer)
	if err := s.keepIncludedAnswer(ctx, turn.RequestID, aerr == nil && berr == nil); err != nil {
		return turn, err
	}
	if aerr != nil {
		turn.Outcome = TurnFailed
		if refusedByRules(aerr) {
			turn.Outcome = TurnStopped
		}
		return stop(turn)
	}
	if turn.ChargedULXC, turn.EntryID, err = s.requestCharge(ctx, workspaceID, turn.RequestID, key); err != nil {
		return turn, fmt.Errorf("economy: reply turn's charge: %w", err)
	}
	if berr != nil {
		turn.Outcome = TurnFailed
		return stop(turn)
	}
	reply, err := s.postThreadMessage(ctx, workspaceID, agentID, ThreadAgent, agentID, body, false)
	if err != nil {
		return turn, err
	}
	turn.Outcome, turn.Reply = TurnAnswered, &reply
	return turn, nil
}
