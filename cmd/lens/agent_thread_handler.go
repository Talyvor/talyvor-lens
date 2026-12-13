package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/proxy"
	"github.com/talyvor/lens/internal/router"
	"github.com/talyvor/lens/internal/workspace"
)

// B68.2 — a thread per agent, kept on the server (internal/economy/agent_thread.go):
//
//	GET  /v1/workspaces/{wsID}/agents/{agentID}/messages   one page, newest first: ?cursor= from next_cursor, ?limit=
//	                                                        (1 to 100); with the caller's read marker (read_at)
//	POST /v1/workspaces/{wsID}/agents/{agentID}/messages   {"body"}: the owner or a person with a role writes to the
//	                                                        agent; text only, up to 4,000 characters, key-shaped
//	                                                        strings cut; 60 messages a minute per thread. B69.5:
//	                                                        "attachments" (ids of the sender's uploads) and "links",
//	                                                        at most 4 in all; with any, "body" may be empty
//	POST /v1/workspaces/{wsID}/agents/{agentID}/attachments B69.5: the request body is one photo (JPEG, PNG, HEIC or
//	                                                        WebP) or PDF, up to 10 MB, its type read from its bytes; a
//	                                                        photo is kept without its metadata (EXIF, GPS); 201 with
//	                                                        its id, which the message that sends it names
//	GET  /v1/workspaces/{wsID}/agents/{agentID}/attachments/{attachmentID}
//	                                                        B69.5: a sent message's photo or PDF as kept, or a link as
//	                                                        {"kind": "link", "url"}
//	POST /v1/workspaces/{wsID}/agents/{agentID}/read       the caller has read the thread up to now
//	GET  /v1/workspaces/{wsID}/agents/{agentID}/thread     B68.4: the thread as the apps draw it, one page oldest first:
//	                                                        the messages, the agent's approvals as requests and decisions
//	                                                        and its payments as receipts (economy.ThreadTimeline); the
//	                                                        newest page first, ?cursor= from next_cursor for the one
//	                                                        before it, ?limit= (1 to 100)
//	POST /v1/workspaces/{wsID}/agents/{agentID}/questions/{questionID}/answer
//	                                                        B69.44: {"answer": n} chooses answer n (from 0) of a question
//	                                                        the agent asked (ask_owner), once (409 after); the choice is
//	                                                        kept as the record and the answer as the person's message to
//	                                                        the agent, which starts its reply turn as a message does
//
// For the workspace's owner and its role sessions: every role reads and marks read, and every role but Viewer writes
// (auth.RoleAllows' threadRoutes). An agent's own key, or any other key, gets 403: an agent reads and writes its own
// thread through its MCP tools (B68.3). An agent of another workspace answers 404. Logs counts only, never a body.
//
// B68.3: each message the owner or a role writes starts one reply turn (economy.AnswerInThread), after the message is
// kept and answered, so the apps show the reply when it lands; a turn the agent's rules or limits refuse leaves the
// owner's message with its stopped line instead.

type agentThreads interface {
	keyAgents
	PostThreadMessage(ctx context.Context, workspaceID, agentID, author, authorID, body string) (economy.ThreadMessage, error)
	ThreadMessages(ctx context.Context, workspaceID, agentID, userID, cursor string, limit int) (economy.ThreadPage, error)
	ThreadTimeline(ctx context.Context, workspaceID, agentID, userID, cursor string, limit int) (economy.ThreadTimelinePage, error)
	MarkThreadRead(ctx context.Context, workspaceID, agentID, userID string) (time.Time, error)
	// B69.5: a photo, a PDF or a link in an owner's message.
	UploadThreadAttachment(ctx context.Context, workspaceID, agentID, uploadedBy string, b []byte) (economy.ThreadAttachment, error)
	PostOwnerMessage(ctx context.Context, workspaceID, agentID, authorID, body string, uploads, links []string) (economy.ThreadMessage, error)
	ThreadAttachment(ctx context.Context, workspaceID, agentID, attachmentID string) (economy.ThreadAttachment, []byte, error)
	ChatList(ctx context.Context, workspaceID, userID string) (economy.ChatList, error)
	// B69.44: the owner answers a question the agent asked.
	AnswerQuestion(ctx context.Context, workspaceID, agentID, questionID, answeredBy string, answer int) (economy.ThreadQuestions, economy.ThreadMessage, error)
}

// threadWriterRoles are the roles that write in an agent's thread beside the owner: every role but Viewer.
var threadWriterRoles = []string{workspace.RoleFinance, workspace.RoleApprover, workspace.RoleAdmin}

// threadPerson is who the caller is in a thread: the person's user id, or the owner's key when it signs in by key.
func threadPerson(req *http.Request) string {
	actx := auth.GetAuthContext(req.Context())
	switch {
	case actx == nil:
		return ""
	case actx.UserID != "":
		return actx.UserID
	case actx.APIKeyID != "":
		return "key:" + actx.APIKeyID
	}
	return actx.WorkspaceID
}

// threadOwnerSide admits the owner and roles to an owner route of a thread, and refuses an agent's own key 403.
func threadOwnerSide(bank agentThreads, next http.HandlerFunc, roles ...string) http.HandlerFunc {
	return ownerOrRole(func(w http.ResponseWriter, req *http.Request) {
		own, err := keyAgent(req, bank)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if own != "" || threadPerson(req) == "" {
			writeJSONErr(w, http.StatusForbidden, "an agent reads and writes its own thread through its tools, not this route")
			return
		}
		next(w, req)
	}, roles...)
}

func writeThreadErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrAgentNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrThreadBody), errors.Is(err, economy.ErrThreadCursor), errors.Is(err, economy.ErrThreadAttachment):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, economy.ErrQuestionAnswer):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, economy.ErrQuestionNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrQuestionAnswered):
		writeJSONErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, economy.ErrAttachmentNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrAttachmentTooBig):
		writeJSONErr(w, http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, economy.ErrAttachmentType):
		writeJSONErr(w, http.StatusUnsupportedMediaType, err.Error())
	case errors.Is(err, economy.ErrAttachmentsWaiting):
		writeJSONErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, economy.ErrThreadBusy):
		w.Header().Set("Retry-After", "60")
		writeJSONErr(w, http.StatusTooManyRequests, err.Error())
	default:
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
	}
}

// threadReplier starts the reply turn of the owner's message messageID in the thread of workspaceID's agent agentID.
type threadReplier func(workspaceID, agentID, messageID string)

// threadTurnTimeout bounds a reply turn: issuing the agent's key, the model's answer and keeping it.
const threadTurnTimeout = 3 * time.Minute

// threadAsker asks the reply turn's model through the proxy as the agent's own key, named as the thread's call.
type threadAsker struct{ p *proxy.Proxy }

func (a threadAsker) AskAsKey(ctx context.Context, workspaceID, scopedKeyID, provider, model, prompt, requestID string) (string, error) {
	return a.p.AskAsKey(proxy.WithAskFeature(ctx, "agent-thread"), workspaceID, scopedKeyID, provider, model, prompt, requestID)
}

// threadKeys issues and revokes the key a reply turn is asked with when the agent has no live key of its own.
type threadKeys interface {
	agentKeyIssuer
	RevokeAPIKey(ctx context.Context, keyID string) error
}

// newThreadReplier runs each reply turn in the background: pick (the model router, as route_model) picks provider's
// model for the prompt, and ask asks it as the agent's own key, so the agent's rules judge the turn and its account
// pays. An agent with no live key is asked on a key issued for this turn only, as Chat's Paid by is (B17.126): it
// expires with the turn and is revoked once the turn ends, so a key the owner revoked is never put back. Logs the
// outcome and the charge, never a body.
func newThreadReplier(bank *economy.DualTokenStore, keys threadKeys, ask economy.PromptAsker,
	pick func(ctx context.Context, provider, requestedModel, prompt string) router.RoutingDecision, provider string) threadReplier {
	return func(workspaceID, agentID, messageID string) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), threadTurnTimeout)
			defer cancel()
			revoke, err := turnKey(ctx, bank, keys, workspaceID, agentID)
			if err != nil {
				slog.Warn("agent thread: reply turn has no key", "workspace_id", workspaceID, "agent_id", agentID, "err", err.Error())
			}
			defer revoke()
			route := func(prompt string) (string, string) {
				d := pick(ctx, provider, "", prompt)
				if d.Provider == "" {
					d.Provider = provider
				}
				return d.Provider, d.Model
			}
			turn, err := bank.AnswerInThread(ctx, ask, route, workspaceID, agentID, messageID)
			if err != nil {
				slog.Warn("agent thread: reply turn failed", "workspace_id", workspaceID, "agent_id", agentID, "err", err.Error())
				return
			}
			slog.Info("agent thread: reply turn", "workspace_id", workspaceID, "agent_id", agentID, "outcome", turn.Outcome,
				"charged_ulxc", turn.ChargedULXC, "request_id", turn.RequestID)
		}()
	}
}

// turnKey makes sure agentID has a live key for one reply turn: its own when it has one, else a proxy key issued now,
// its plaintext discarded, expiring with the turn; revoke revokes that one and does nothing for the agent's own.
func turnKey(ctx context.Context, bank *economy.DualTokenStore, keys threadKeys, workspaceID, agentID string) (revoke func(), err error) {
	revoke = func() {}
	if key, err := bank.AgentKey(ctx, workspaceID, agentID); err != nil || key != "" {
		return revoke, err
	}
	expires := time.Now().Add(threadTurnTimeout)
	_, key, err := keys.CreateAPIKey(ctx, workspaceID, "Reply in its chat", []string{"proxy"}, &expires)
	if err != nil {
		return revoke, fmt.Errorf("the agent's key for this reply: %w", err)
	}
	revoke = func() {
		if err := keys.RevokeAPIKey(context.WithoutCancel(ctx), key.ID); err != nil {
			slog.Warn("agent thread: the reply's key was not revoked; it expires with the turn", "agent_id", agentID, "err", err.Error())
		}
	}
	if err := bank.AttachAgentKey(ctx, workspaceID, agentID, key.ID); err != nil {
		revoke()
		return func() {}, err
	}
	return revoke, nil
}

// threadLimit reads a page's ?limit= (1 to ThreadPageMax, that when absent), or answers 400.
func threadLimit(w http.ResponseWriter, req *http.Request) (int, bool) {
	q := req.URL.Query().Get("limit")
	if q == "" {
		return economy.ThreadPageMax, true
	}
	n, err := strconv.Atoi(q)
	if err != nil || n < 1 || n > economy.ThreadPageMax {
		writeJSONErr(w, http.StatusBadRequest, "limit must be between 1 and 100")
		return 0, false
	}
	return n, true
}

func mountAgentThreadRoutes(r chi.Router, bank agentThreads, reply threadReplier) {
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/messages", threadOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		limit := economy.ThreadPageMax
		if q := req.URL.Query().Get("limit"); q != "" {
			n, err := strconv.Atoi(q)
			if err != nil || n < 1 || n > economy.ThreadPageMax {
				writeJSONErr(w, http.StatusBadRequest, "limit must be between 1 and 100")
				return
			}
			limit = n
		}
		page, err := bank.ThreadMessages(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"),
			threadPerson(req), req.URL.Query().Get("cursor"), limit)
		if err != nil {
			writeThreadErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, page)
	}, workspace.Roles...))
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/thread", threadOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) { // B68.4
		limit, ok := threadLimit(w, req)
		if !ok {
			return
		}
		wsID, agentID := chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID")
		page, err := bank.ThreadTimeline(req.Context(), wsID, agentID, threadPerson(req), req.URL.Query().Get("cursor"), limit)
		if err != nil {
			writeThreadErr(w, err)
			return
		}
		slog.Info("agent thread: timeline read", "workspace_id", wsID, "agent_id", agentID, "items", len(page.Items))
		writeJSONOK(w, http.StatusOK, page)
	}, workspace.Roles...))
	r.Get("/v1/workspaces/{wsID}/chats", threadOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) { // B68.5
		wsID := chi.URLParam(req, "wsID")
		list, err := bank.ChatList(req.Context(), wsID, threadPerson(req))
		if err != nil {
			writeThreadErr(w, err)
			return
		}
		slog.Info("chat list: read", "workspace_id", wsID, "rows", len(list.Chats))
		writeJSONOK(w, http.StatusOK, list)
	}, workspace.Roles...))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/messages", threadOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Body        string   `json:"body"`
			Attachments []string `json:"attachments"` // B69.5
			Links       []string `json:"links"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 64<<10)).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, "body must be {\"body\": \"the message, as text\"}")
			return
		}
		body, err := economy.CleanOwnerBody(in.Body, len(in.Attachments)+len(in.Links))
		if err != nil {
			writeThreadErr(w, err)
			return
		}
		links := make([]string, len(in.Links))
		for i, l := range in.Links {
			if links[i], err = economy.CleanThreadLink(l); err != nil {
				writeThreadErr(w, err)
				return
			}
		}
		wsID, agentID := chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID")
		m, err := bank.PostOwnerMessage(req.Context(), wsID, agentID, threadPerson(req), body, in.Attachments, links)
		if err != nil {
			writeThreadErr(w, err)
			return
		}
		slog.Info("agent thread: message kept", "workspace_id", wsID, "agent_id", agentID, "author", m.Author,
			"chars", utf8.RuneCountInString(m.Body), "attachments", len(m.Attachments))
		writeJSONOK(w, http.StatusCreated, m)
		if reply != nil { // B68.3
			reply(wsID, agentID, m.ID)
		}
	}, threadWriterRoles...))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/questions/{questionID}/answer", threadOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) { // B69.44
		var in struct {
			Answer *int `json:"answer"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<10)).Decode(&in); err != nil || in.Answer == nil {
			writeJSONErr(w, http.StatusBadRequest, "body must be {\"answer\": the chosen answer's number, from 0}")
			return
		}
		wsID, agentID := chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID")
		asked, m, err := bank.AnswerQuestion(req.Context(), wsID, agentID, chi.URLParam(req, "questionID"), threadPerson(req), *in.Answer)
		if err != nil {
			writeThreadErr(w, err)
			return
		}
		slog.Info("agent thread: question answered", "workspace_id", wsID, "agent_id", agentID, "questions", asked.ID)
		writeJSONOK(w, http.StatusOK, map[string]any{"questions": asked, "message": m})
		if reply != nil { // the answer is the owner's message: the agent's reply turn starts as for any (B68.3)
			reply(wsID, agentID, m.ID)
		}
	}, threadWriterRoles...))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/attachments", threadOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) { // B69.5
		b, err := io.ReadAll(io.LimitReader(req.Body, economy.ThreadAttachmentBytesMax+1))
		if err != nil {
			writeJSONErr(w, http.StatusBadRequest, "the photo or PDF could not be read: send it again")
			return
		}
		if len(b) > economy.ThreadAttachmentBytesMax {
			writeThreadErr(w, economy.ErrAttachmentTooBig)
			return
		}
		wsID, agentID := chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID")
		a, err := bank.UploadThreadAttachment(req.Context(), wsID, agentID, threadPerson(req), b)
		if err != nil {
			writeThreadErr(w, err)
			return
		}
		slog.Info("agent thread: attachment uploaded", "workspace_id", wsID, "agent_id", agentID, "kind", a.Kind, "bytes", a.Bytes)
		writeJSONOK(w, http.StatusCreated, a)
	}, threadWriterRoles...))
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/attachments/{attachmentID}", threadOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) { // B69.5
		a, data, err := bank.ThreadAttachment(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), chi.URLParam(req, "attachmentID"))
		if err != nil {
			writeThreadErr(w, err)
			return
		}
		w.Header().Set("Cache-Control", "private, no-store")
		if a.Kind == economy.AttachmentLink {
			writeJSONOK(w, http.StatusOK, a)
			return
		}
		// Only what Lens kept, in the type read from its bytes, and never run as a page.
		w.Header().Set("Content-Type", a.Type)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		if a.Kind == economy.AttachmentPDF {
			w.Header().Set("Content-Disposition", `attachment; filename="attachment-`+a.ID+`.pdf"`)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}, workspace.Roles...))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/read", threadOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		at, err := bank.MarkThreadRead(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), threadPerson(req))
		if err != nil {
			writeThreadErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"agent_id": chi.URLParam(req, "agentID"), "read_at": at})
	}, workspace.Roles...))
}
