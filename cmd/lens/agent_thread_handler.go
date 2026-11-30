package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/workspace"
)

// B68.2 — a thread per agent, kept on the server (internal/economy/agent_thread.go):
//
//	GET  /v1/workspaces/{wsID}/agents/{agentID}/messages   one page, newest first: ?cursor= from next_cursor, ?limit=
//	                                                        (1 to 100); with the caller's read marker (read_at)
//	POST /v1/workspaces/{wsID}/agents/{agentID}/messages   {"body"}: the owner or a person with a role writes to the
//	                                                        agent; text only, up to 4,000 characters, key-shaped
//	                                                        strings cut; 60 messages a minute per thread
//	POST /v1/workspaces/{wsID}/agents/{agentID}/read       the caller has read the thread up to now
//
// For the workspace's owner and its role sessions: every role reads and marks read, and every role but Viewer writes
// (auth.RoleAllows' threadRoutes). An agent's own key, or any other key, gets 403: an agent reads and writes its own
// thread through its MCP tools (B68.3). An agent of another workspace answers 404. Logs counts only, never a body.

type agentThreads interface {
	keyAgents
	PostThreadMessage(ctx context.Context, workspaceID, agentID, author, authorID, body string) (economy.ThreadMessage, error)
	ThreadMessages(ctx context.Context, workspaceID, agentID, userID, cursor string, limit int) (economy.ThreadPage, error)
	MarkThreadRead(ctx context.Context, workspaceID, agentID, userID string) (time.Time, error)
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
	case errors.Is(err, economy.ErrThreadBody), errors.Is(err, economy.ErrThreadCursor):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, economy.ErrThreadBusy):
		w.Header().Set("Retry-After", "60")
		writeJSONErr(w, http.StatusTooManyRequests, err.Error())
	default:
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
	}
}

func mountAgentThreadRoutes(r chi.Router, bank agentThreads) {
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
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/messages", threadOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Body string `json:"body"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 64<<10)).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, "body must be {\"body\": \"the message, as text\"}")
			return
		}
		body, err := economy.CleanThreadBody(in.Body)
		if err != nil {
			writeThreadErr(w, err)
			return
		}
		wsID, agentID := chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID")
		m, err := bank.PostThreadMessage(req.Context(), wsID, agentID, economy.ThreadOwner, threadPerson(req), body)
		if err != nil {
			writeThreadErr(w, err)
			return
		}
		slog.Info("agent thread: message kept", "workspace_id", wsID, "agent_id", agentID, "author", m.Author,
			"chars", utf8.RuneCountInString(m.Body))
		writeJSONOK(w, http.StatusCreated, m)
	}, threadWriterRoles...))
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/read", threadOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		at, err := bank.MarkThreadRead(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), threadPerson(req))
		if err != nil {
			writeThreadErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"agent_id": chi.URLParam(req, "agentID"), "read_at": at})
	}, workspace.Roles...))
}
