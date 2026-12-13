package economy

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/redact"
)

// agent_thread_questions.go — B69.44: THE AGENT'S THREE QUESTIONS IN ITS THREAD.
//
// An agent asks its owner up to QuestionsMax questions at once with its MCP tool ask_owner (CHAT-DESIGN.md section 9,
// screen 12, "Three questions": Dates, Who, Budget, each one tap). Each question is a short label and two to five short
// answers, kept as the agent wrote them but cleaned as any agent text is: control characters dropped, white space run
// together, key-shaped strings cut (redact.Secrets), at most QuestionTextMax characters each. They are one item of the
// thread's timeline ("questions"). The owner, or a person with a writer role, answers a question once, by choosing one
// of its answers: the choice is kept as the record the apps draw, and the answer ("Dates: Fri 11 to Sun 13 Dec") is kept
// in the same transaction as the owner's message to the agent, so the agent reads it as it reads any. No money moves.

// QuestionsMax is the most questions an agent asks at once; QuestionAnswersMin and QuestionAnswersMax bound a question's
// answers, and QuestionTextMax a label or an answer, in characters.
const (
	QuestionsMax       = 3
	QuestionAnswersMin = 2
	QuestionAnswersMax = 5
	QuestionTextMax    = 40
)

// ThreadItemQuestions is the questions an agent asked its owner at once, with the answers chosen so far.
const ThreadItemQuestions = "questions"

var (
	// ErrQuestions is questions that cannot be asked as they are, said in words.
	ErrQuestions = errors.New("economy: questions")
	// ErrQuestionNotFound is a question that is not in this agent's thread.
	ErrQuestionNotFound = errors.New("economy: there is no such question in this agent's chat")
	// ErrQuestionAnswer is an answer that is not one of the question's.
	ErrQuestionAnswer = errors.New("economy: answer")
	// ErrQuestionAnswered is a question already answered: its answer is the record.
	ErrQuestionAnswered = errors.New("economy: this question is already answered")
)

// ThreadQuestionIn is one question as the agent asks it.
type ThreadQuestionIn struct {
	Label   string   `json:"label"`
	Answers []string `json:"answers"`
}

// ThreadQuestion is one question in a thread: Chosen is the index of the answer the owner chose, null until then.
type ThreadQuestion struct {
	ID         string     `json:"id"`
	Label      string     `json:"label"`
	Answers    []string   `json:"answers"`
	Chosen     *int       `json:"chosen"`
	AnsweredAt *time.Time `json:"answered_at,omitempty"`
	MessageID  string     `json:"message_id,omitempty"` // the owner's message that handed the answer to the agent
}

// ThreadQuestions is the questions an agent asked at once, in the order it asked them.
type ThreadQuestions struct {
	ID        string           `json:"id"`
	AgentID   string           `json:"agent_id"`
	Questions []ThreadQuestion `json:"questions"`
	CreatedAt time.Time        `json:"created_at"`
}

// cleanQuestionText is s on one line, as an agent's text is kept, or refused in words naming what it is.
func cleanQuestionText(what, s string) (string, error) {
	s = redact.Secrets(strings.Join(strings.Fields(cleanBody(s)), " "))
	if s == "" {
		return "", fmt.Errorf("%w: %s needs some words", ErrQuestions, what)
	}
	if n := utf8.RuneCountInString(s); n > QuestionTextMax {
		return "", fmt.Errorf("%w: %s is %d characters, and it may be at most %d", ErrQuestions, what, n, QuestionTextMax)
	}
	return s, nil
}

// CleanQuestions is in as it is kept, or ErrQuestions in words.
func CleanQuestions(in []ThreadQuestionIn) ([]ThreadQuestionIn, error) {
	if len(in) < 1 || len(in) > QuestionsMax {
		return nil, fmt.Errorf("%w: ask from 1 to %d questions at once, not %d", ErrQuestions, QuestionsMax, len(in))
	}
	out := make([]ThreadQuestionIn, len(in))
	for i, q := range in {
		label, err := cleanQuestionText("question "+strconv.Itoa(i+1)+"'s label", q.Label)
		if err != nil {
			return nil, err
		}
		if len(q.Answers) < QuestionAnswersMin || len(q.Answers) > QuestionAnswersMax {
			return nil, fmt.Errorf("%w: %q needs from %d to %d answers, not %d", ErrQuestions, label, QuestionAnswersMin, QuestionAnswersMax, len(q.Answers))
		}
		answers := make([]string, len(q.Answers))
		seen := map[string]bool{}
		for j, a := range q.Answers {
			if answers[j], err = cleanQuestionText(strconv.Quote(label)+"'s answer "+strconv.Itoa(j+1), a); err != nil {
				return nil, err
			}
			k := strings.ToLower(answers[j])
			if seen[k] {
				return nil, fmt.Errorf("%w: %q has the answer %q twice", ErrQuestions, label, answers[j])
			}
			seen[k] = true
		}
		out[i] = ThreadQuestionIn{Label: label, Answers: answers}
	}
	return out, nil
}

// AskOwner keeps in, cleaned (CleanQuestions), as the questions workspaceID's agent agentID asks its owner, one item of
// its thread. They count against the thread's pace as a message does: ErrThreadBusy once it has taken ThreadPerMinute.
func (s *DualTokenStore) AskOwner(ctx context.Context, workspaceID, agentID string, in []ThreadQuestionIn) (ThreadQuestions, error) {
	asked := ThreadQuestions{AgentID: agentID, Questions: []ThreadQuestion{}}
	in, err := CleanQuestions(in)
	if err != nil {
		return asked, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return asked, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := threadAgent(ctx, tx, workspaceID, agentID); err != nil {
		return asked, err
	}
	if err := lockThread(ctx, tx, workspaceID, agentID, true); err != nil {
		return asked, err
	}
	var recent int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM agent_thread_asks
		WHERE workspace_id = $1 AND agent_id = $2 AND created_at > now() - interval '1 minute'`, workspaceID, agentID).Scan(&recent); err != nil {
		return asked, err
	}
	if recent >= ThreadPerMinute {
		return asked, ErrThreadBusy
	}
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO agent_thread_asks (workspace_id, agent_id) VALUES ($1, $2) RETURNING id, created_at`,
		workspaceID, agentID).Scan(&id, &asked.CreatedAt); err != nil {
		return asked, err
	}
	asked.ID = strconv.FormatInt(id, 10)
	for i, q := range in {
		var qid int64
		if err := tx.QueryRow(ctx, `INSERT INTO agent_thread_questions (workspace_id, ask_id, position, label, answers)
			VALUES ($1, $2, $3, $4, $5) RETURNING id`, workspaceID, id, i+1, q.Label, q.Answers).Scan(&qid); err != nil {
			return asked, err
		}
		asked.Questions = append(asked.Questions, ThreadQuestion{ID: strconv.FormatInt(qid, 10), Label: q.Label, Answers: q.Answers})
	}
	return asked, tx.Commit(ctx)
}

// AnswerQuestion chooses answer (its index) for question questionID in the thread of workspaceID's agent agentID, by
// the person answeredBy, once, and keeps the answer as that person's message to the agent in the same transaction.
// ErrQuestionNotFound for a question not in this thread, ErrQuestionAnswer for an index that is not one of its answers,
// ErrQuestionAnswered once it is answered, ErrThreadBusy at the thread's pace.
func (s *DualTokenStore) AnswerQuestion(ctx context.Context, workspaceID, agentID, questionID, answeredBy string, answer int) (ThreadQuestions, ThreadMessage, error) {
	var asked ThreadQuestions
	m := ThreadMessage{Author: ThreadOwner, AuthorID: answeredBy}
	qid, err := strconv.ParseInt(questionID, 10, 64)
	if err != nil {
		return asked, m, ErrQuestionNotFound
	}
	if answeredBy == "" {
		return asked, m, fmt.Errorf("%w: an answer needs the person who gave it", ErrQuestionAnswer)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return asked, m, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := threadAgent(ctx, tx, workspaceID, agentID); err != nil {
		return asked, m, err
	}
	if err := lockThread(ctx, tx, workspaceID, agentID, true); err != nil {
		return asked, m, err
	}
	var askID int64
	var label string
	var answers []string
	var chosen *int
	err = tx.QueryRow(ctx, `SELECT q.ask_id, q.label, q.answers, q.chosen FROM agent_thread_questions q
		JOIN agent_thread_asks a ON a.id = q.ask_id AND a.workspace_id = q.workspace_id
		WHERE q.id = $1 AND q.workspace_id = $2 AND a.agent_id = $3 FOR UPDATE OF q`, qid, workspaceID, agentID).Scan(&askID, &label, &answers, &chosen)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return asked, m, ErrQuestionNotFound
	case err != nil:
		return asked, m, err
	case chosen != nil:
		return asked, m, ErrQuestionAnswered
	case answer < 0 || answer >= len(answers):
		return asked, m, fmt.Errorf("%w: %q has answers 0 to %d, not %d", ErrQuestionAnswer, label, len(answers)-1, answer)
	}
	m.Body = label + ": " + answers[answer]
	mid, err := keepThreadMessage(ctx, tx, workspaceID, agentID, &m)
	if err != nil {
		return asked, m, err
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_thread_questions SET chosen = $1, answered_by = $2, answered_at = $3, message_id = $4
		WHERE id = $5 AND workspace_id = $6`, answer, answeredBy, m.CreatedAt, mid, qid, workspaceID); err != nil {
		return asked, m, err
	}
	all, err := threadQuestions(ctx, tx, workspaceID, agentID, []int64{askID})
	if err != nil {
		return asked, m, err
	}
	if len(all) == 1 {
		asked = all[0]
	}
	return asked, m, tx.Commit(ctx)
}

// threadQuestions reads asks ids of workspaceID's agent agentID, each with its questions in order, in the order given.
func threadQuestions(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, workspaceID, agentID string, ids []int64) ([]ThreadQuestions, error) {
	rows, err := q.Query(ctx, `SELECT a.id, a.created_at, q.id, q.label, q.answers, q.chosen, q.answered_at, COALESCE(q.message_id::text, '')
		FROM agent_thread_asks a JOIN agent_thread_questions q ON q.ask_id = a.id AND q.workspace_id = a.workspace_id
		WHERE a.workspace_id = $1 AND a.agent_id = $2 AND a.id = ANY($3)
		ORDER BY a.id, q.position`, workspaceID, agentID, ids)
	if err != nil {
		return nil, fmt.Errorf("economy: thread questions: %w", err)
	}
	defer rows.Close()
	byID := map[int64]*ThreadQuestions{}
	for rows.Next() {
		var askID, qid int64
		var at time.Time
		var tq ThreadQuestion
		if err := rows.Scan(&askID, &at, &qid, &tq.Label, &tq.Answers, &tq.Chosen, &tq.AnsweredAt, &tq.MessageID); err != nil {
			return nil, fmt.Errorf("economy: thread questions: %w", err)
		}
		tq.ID = strconv.FormatInt(qid, 10)
		a := byID[askID]
		if a == nil {
			a = &ThreadQuestions{ID: strconv.FormatInt(askID, 10), AgentID: agentID, CreatedAt: at}
			byID[askID] = a
		}
		a.Questions = append(a.Questions, tq)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]ThreadQuestions, 0, len(ids))
	for _, id := range ids {
		if a := byID[id]; a != nil {
			out = append(out, *a)
		}
	}
	return out, nil
}

// timelineQuestions reads the questions the agent asked its owner, each with the answers chosen so far.
func (s *DualTokenStore) timelineQuestions(ctx context.Context, workspaceID, agentID string, k timelineKey, n int) ([]ThreadItem, error) {
	rows, err := s.pool.Query(ctx, `SELECT id FROM agent_thread_asks
		WHERE workspace_id = $1 AND agent_id = $2 AND (created_at < $3 OR (created_at = $3 AND ($5::int > 0 OR ($5::int = 0 AND id < $6))))
		ORDER BY created_at DESC, id DESC LIMIT $4`, k.args(timelineQuestions, workspaceID, agentID, n)...)
	if err != nil {
		return nil, fmt.Errorf("economy: thread questions: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("economy: thread questions: %w", err)
	}
	asks, err := threadQuestions(ctx, s.pool, workspaceID, agentID, ids)
	if err != nil {
		return nil, err
	}
	out := make([]ThreadItem, 0, len(asks))
	for i := range asks {
		a := &asks[i]
		num, _ := strconv.ParseInt(a.ID, 10, 64)
		out = append(out, ThreadItem{Kind: ThreadItemQuestions, At: a.CreatedAt, About: a.ID, Questions: a, source: timelineQuestions,
			sourceID: a.ID, sortID: num})
	}
	return out, nil
}
