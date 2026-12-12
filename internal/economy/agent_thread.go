package economy

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/redact"
)

// agent_thread.go — B68.2: A THREAD PER AGENT, KEPT ON THE SERVER.
//
// Each agent has one thread with its workspace: what the owner (or a person with a role) and the agent write to each
// other. A message is text only, never a card or markup: up to ThreadBodyMax characters, its control characters
// dropped but for line breaks and tabs, and key-shaped strings cut (redact.Secrets) before it is kept, as a task is
// (B62.2). A thread takes at most ThreadPerMinute messages a minute, from both sides together. Each person's read
// marker (agent_thread_reads) says which of the agent's messages are new to them. The first line of an agent chat is
// drawn by the apps and never stored.

// ThreadBodyMax is the most characters a message may have.
const ThreadBodyMax = 4000

// ThreadPerMinute is the most messages a thread takes in a minute.
const ThreadPerMinute = 60

// ThreadPageMax is the most messages one page answers.
const ThreadPageMax = 100

// The two sides of a thread.
const (
	ThreadOwner = "owner"
	ThreadAgent = "agent"
)

var (
	// ErrThreadBody is a message that cannot be kept: empty, or over ThreadBodyMax characters.
	ErrThreadBody = errors.New("economy: message")
	// ErrThreadBusy is a thread that has taken ThreadPerMinute messages in the last minute.
	ErrThreadBusy = errors.New("economy: this thread has taken 60 messages in the last minute: wait a moment and send it again")
	// ErrThreadCursor is a cursor this thread did not give.
	ErrThreadCursor = errors.New("economy: cursor")
)

// ThreadMessage is one message in an agent's thread.
type ThreadMessage struct {
	ID        string    `json:"id"`
	Author    string    `json:"author"`    // owner | agent
	AuthorID  string    `json:"author_id"` // the person's user id, or the agent's id
	Body      string    `json:"body"`      // plain text
	CreatedAt time.Time `json:"created_at"`
	// Stopped is, on an owner's message, the plain line saying why the agent wrote no reply to it (B68.3).
	Stopped string `json:"stopped,omitempty"`
	// Attachments are, on an owner's message, its photos, PDFs and links, in order (B69.5).
	Attachments []ThreadAttachment `json:"attachments,omitempty"`
}

// ThreadPage is one page of a thread, newest first; NextCursor fetches the older page after it, "" when there is none.
type ThreadPage struct {
	AgentID    string          `json:"agent_id"`
	Messages   []ThreadMessage `json:"messages"`
	NextCursor string          `json:"next_cursor,omitempty"`
	ReadAt     *time.Time      `json:"read_at"` // the caller's read marker; null before they first read it
}

// CleanThreadBody is body as it is kept: valid UTF-8, without control characters but line breaks and tabs, trimmed,
// without key-shaped strings. An empty one, or one over ThreadBodyMax characters, is refused in words.
func CleanThreadBody(body string) (string, error) {
	body = cleanBody(body)
	if body == "" {
		return "", fmt.Errorf("%w: a message needs some text", ErrThreadBody)
	}
	if n := utf8.RuneCountInString(body); n > ThreadBodyMax {
		return "", fmt.Errorf("%w: the message is %d characters, and it may be at most %d", ErrThreadBody, n, ThreadBodyMax)
	}
	return redact.Secrets(body), nil
}

// CleanOwnerBody is CleanThreadBody, but a message carrying attachments (B69.5) may have no text: then it is "".
func CleanOwnerBody(body string, attachments int) (string, error) {
	if attachments > 0 && cleanBody(body) == "" {
		return "", nil
	}
	return CleanThreadBody(body)
}

// cleanBody is body as valid UTF-8, without control characters but line breaks and tabs, trimmed.
func cleanBody(body string) string {
	body = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, strings.ToValidUTF8(strings.ReplaceAll(body, "\r\n", "\n"), ""))
	return strings.TrimSpace(body)
}

// threadAgent refuses ErrAgentNotFound unless agentID is one of workspaceID's agents.
func threadAgent(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, workspaceID, agentID string) error {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM agent_accounts WHERE id = $1 AND workspace_id = $2`, agentID, workspaceID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAgentNotFound
	}
	return err
}

// PostThreadMessage keeps body, already cleaned (CleanThreadBody), in the thread of workspaceID's agent agentID,
// written by author (ThreadOwner or ThreadAgent) whose id is authorID. ErrThreadBusy once the thread has taken
// ThreadPerMinute messages in the last minute.
func (s *DualTokenStore) PostThreadMessage(ctx context.Context, workspaceID, agentID, author, authorID, body string) (ThreadMessage, error) {
	return s.postThreadMessage(ctx, workspaceID, agentID, author, authorID, body, true)
}

// postThreadMessage keeps a message; capped, it is refused ErrThreadBusy once the thread has taken ThreadPerMinute
// messages in the last minute. An agent's reply turn was admitted under the cap before it was asked (B68.3), so its
// reply, already paid for, is kept uncapped.
func (s *DualTokenStore) postThreadMessage(ctx context.Context, workspaceID, agentID, author, authorID, body string, capped bool) (ThreadMessage, error) {
	return s.postThreadMessageWith(ctx, workspaceID, agentID, author, authorID, body, capped, nil, nil)
}

// postThreadMessageWith is postThreadMessage carrying an owner's uploads and links (B69.5); with them the body may be "".
func (s *DualTokenStore) postThreadMessageWith(ctx context.Context, workspaceID, agentID, author, authorID, body string, capped bool,
	uploads, links []string) (ThreadMessage, error) {
	m := ThreadMessage{Author: author, AuthorID: authorID, Body: body}
	if author != ThreadOwner && author != ThreadAgent || author == ThreadAgent && len(uploads)+len(links) > 0 {
		return m, fmt.Errorf("economy: a thread's author is %q or %q, and only the owner's side attaches", ThreadOwner, ThreadAgent)
	}
	if body == "" && len(uploads)+len(links) == 0 || authorID == "" {
		return m, fmt.Errorf("%w: a message needs some text and its author", ErrThreadBody)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return m, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := threadAgent(ctx, tx, workspaceID, agentID); err != nil {
		return m, err
	}
	if err := lockThread(ctx, tx, workspaceID, agentID, capped); err != nil {
		return m, err
	}
	id, err := keepThreadMessage(ctx, tx, workspaceID, agentID, &m)
	if err != nil {
		return m, err
	}
	if len(uploads)+len(links) > 0 {
		if m.Attachments, err = attachToMessage(ctx, tx, workspaceID, agentID, authorID, id, uploads, links); err != nil {
			return m, err
		}
	}
	return m, tx.Commit(ctx)
}

// lockThread takes the thread of workspaceID's agent agentID for this transaction, one writer at a time, so the count
// below is the thread's own; capped, it refuses ErrThreadBusy once the thread has taken ThreadPerMinute messages in the
// last minute.
func lockThread(ctx context.Context, tx pgx.Tx, workspaceID, agentID string, capped bool) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('agent_thread:' || $1 || ':' || $2, 0))`,
		workspaceID, agentID); err != nil {
		return err
	}
	var recent int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM agent_thread_messages
		WHERE workspace_id = $1 AND agent_id = $2 AND created_at > now() - interval '1 minute'`, workspaceID, agentID).Scan(&recent); err != nil {
		return err
	}
	if capped && recent >= ThreadPerMinute {
		return ErrThreadBusy
	}
	return nil
}

// keepThreadMessage inserts m in the thread of workspaceID's agent agentID under lockThread, setting its id and when it
// was kept.
func keepThreadMessage(ctx context.Context, tx pgx.Tx, workspaceID, agentID string, m *ThreadMessage) (int64, error) {
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO agent_thread_messages (workspace_id, agent_id, author, author_id, body)
		VALUES ($1, $2, $3, $4, $5) RETURNING id, created_at`, workspaceID, agentID, m.Author, m.AuthorID, m.Body).Scan(&id, &m.CreatedAt); err != nil {
		return 0, err
	}
	m.ID = strconv.FormatInt(id, 10)
	return id, nil
}

// threadCursor is the position of the last message of a page: the next page starts after it.
func threadCursor(at time.Time, id int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(at.UnixMicro(), 10) + "." + strconv.FormatInt(id, 10)))
}

func parseThreadCursor(c string) (time.Time, int64, error) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, 0, ErrThreadCursor
	}
	us, id, ok := strings.Cut(string(raw), ".")
	at, err1 := strconv.ParseInt(us, 10, 64)
	n, err2 := strconv.ParseInt(id, 10, 64)
	if !ok || err1 != nil || err2 != nil {
		return time.Time{}, 0, ErrThreadCursor
	}
	return time.UnixMicro(at), n, nil
}

// ThreadMessages is one page of limit messages (1 to ThreadPageMax) of the thread of workspaceID's agent agentID,
// newest first, starting after cursor ("" for the newest), with userID's read marker.
func (s *DualTokenStore) ThreadMessages(ctx context.Context, workspaceID, agentID, userID, cursor string, limit int) (ThreadPage, error) {
	page := ThreadPage{AgentID: agentID, Messages: []ThreadMessage{}}
	if limit < 1 || limit > ThreadPageMax {
		limit = ThreadPageMax
	}
	if err := threadAgent(ctx, s.pool, workspaceID, agentID); err != nil {
		return page, err
	}
	before, beforeID := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), int64(1<<63-1)
	if cursor != "" {
		var err error
		if before, beforeID, err = parseThreadCursor(cursor); err != nil {
			return page, err
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT id, author, author_id, body, created_at, COALESCE(reply_stopped, '') FROM agent_thread_messages
		WHERE workspace_id = $1 AND agent_id = $2 AND (created_at, id) < ($3, $4)
		ORDER BY created_at DESC, id DESC LIMIT $5`, workspaceID, agentID, before, beforeID, limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	var lastAt time.Time
	var lastID int64
	for rows.Next() {
		var m ThreadMessage
		var id int64
		if err := rows.Scan(&id, &m.Author, &m.AuthorID, &m.Body, &m.CreatedAt, &m.Stopped); err != nil {
			return page, err
		}
		if len(page.Messages) == limit {
			page.NextCursor = threadCursor(lastAt, lastID)
			break
		}
		m.ID = strconv.FormatInt(id, 10)
		page.Messages = append(page.Messages, m)
		lastAt, lastID = m.CreatedAt, id
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	rows.Close()
	msgs := make([]*ThreadMessage, len(page.Messages))
	for i := range page.Messages {
		msgs[i] = &page.Messages[i]
	}
	if err := s.withAttachments(ctx, workspaceID, agentID, msgs, true); err != nil {
		return page, err
	}
	var read time.Time
	err = s.pool.QueryRow(ctx, `SELECT read_at FROM agent_thread_reads WHERE workspace_id = $1 AND agent_id = $2 AND user_id = $3`,
		workspaceID, agentID, userID).Scan(&read)
	switch {
	case err == nil:
		page.ReadAt = &read
	case !errors.Is(err, pgx.ErrNoRows):
		return page, err
	}
	return page, nil
}

// MarkThreadRead moves userID's read marker on the thread of workspaceID's agent agentID to now, never back.
func (s *DualTokenStore) MarkThreadRead(ctx context.Context, workspaceID, agentID, userID string) (time.Time, error) {
	if err := threadAgent(ctx, s.pool, workspaceID, agentID); err != nil {
		return time.Time{}, err
	}
	var at time.Time
	err := s.pool.QueryRow(ctx, `INSERT INTO agent_thread_reads (workspace_id, agent_id, user_id) VALUES ($1, $2, $3)
		ON CONFLICT (workspace_id, agent_id, user_id) DO UPDATE SET read_at = GREATEST(agent_thread_reads.read_at, EXCLUDED.read_at)
		RETURNING read_at`, workspaceID, agentID, userID).Scan(&at)
	return at, err
}
