package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/partners"
)

// B68.35 — a link for someone not on Talyvor yet (internal/economy/chat_invites.go). The person signed in sends a
// link, by their own session only (chatPerson); whoever opens it sees only the sender's chosen name, signs up, passes
// the identity check and takes a handle, then uses it to become the sender's contact.
//
//	POST /v1/chat/invites               {} makes a link to share: {"id", "link", "expires_at"}; {"phone"} texts it to
//	                                    that one UK number instead: {"id", "expires_at", "sandbox"}, with "link" only
//	                                    when the Sandbox sender sent nothing. Texts are limited a day (429); a number
//	                                    that answered STOP or that the sender refused is never texted (409)
//	POST /v1/chat/invites/{token}/use   become the sender's contact: {"person"}; used or expired 410, your own 409
//	GET  /v1/public/chat-invites/{token} signed out: {"name", "expires_at"} of a link that still works, else 410
//
// Logs counts only: never a number, a name, a token or who invited whom.

type chatInviteBank interface {
	MakeChatInvite(ctx context.Context, workspaceID, caller string) (economy.ChatInvite, error)
	TextChatInvite(ctx context.Context, workspaceID, caller, phone string, texter partners.InviteTexter) (economy.ChatInvite, error)
	UseChatInvite(ctx context.Context, caller, token string) (economy.ChatPerson, error)
}

func writePersonInviteErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrChatInviteNumber):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, economy.ErrChatInviteTextsOff):
		writeJSONErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, economy.ErrChatInviteGone):
		writeJSONErr(w, http.StatusGone, err.Error())
	case errors.Is(err, economy.ErrChatInviteOwn), errors.Is(err, economy.ErrChatInviteNotTexted):
		writeJSONErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, economy.ErrChatInviteTexts):
		w.Header().Set("Retry-After", "86400")
		writeJSONErr(w, http.StatusTooManyRequests, err.Error())
	default:
		writeChatPeopleErr(w, err)
	}
}

// mountChatInviteRoutes mounts the signed-in routes; texts go through sender, the configured text sender.
func mountChatInviteRoutes(r chi.Router, bank chatInviteBank, sender func() partners.TextSender) {
	r.Post("/v1/chat/invites", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		var in struct {
			Phone string `json:"phone"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
			writeJSONErr(w, http.StatusBadRequest, `body must be {} for a link or {"phone"} to text it`)
			return
		}
		if in.Phone == "" {
			inv, err := bank.MakeChatInvite(req.Context(), ws, user)
			if err != nil {
				writePersonInviteErr(w, err)
				return
			}
			slog.Info("chat invites: made", "workspace_id", ws, "via", "link", "count", 1)
			writeJSONOK(w, http.StatusCreated, inv)
			return
		}
		texter := partners.TextSenderFor(sender(), in.Phone)
		invites, ok := texter.(partners.InviteTexter)
		if !ok {
			writeJSONErr(w, http.StatusServiceUnavailable, "invites can't be texted yet; share the link instead")
			return
		}
		inv, err := bank.TextChatInvite(req.Context(), ws, user, in.Phone, invites)
		if err != nil {
			slog.Info("chat invites: not texted", "workspace_id", ws, "count", 1)
			writePersonInviteErr(w, err)
			return
		}
		slog.Info("chat invites: made", "workspace_id", ws, "via", "text", "count", 1)
		out := struct {
			economy.ChatInvite
			Sandbox bool `json:"sandbox"`
		}{inv, texter.Sandbox()}
		if !out.Sandbox {
			out.Link = ""
		}
		writeJSONOK(w, http.StatusCreated, out)
	}))
	r.Post("/v1/chat/invites/{token}/use", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		p, err := bank.UseChatInvite(req.Context(), user, chi.URLParam(req, "token"))
		if err != nil {
			writePersonInviteErr(w, err)
			return
		}
		slog.Info("chat invites: used", "workspace_id", ws, "count", 1)
		writeJSONOK(w, http.StatusOK, map[string]any{"person": p})
	}))
}

// publicChatInviteHandler answers what a link shows whoever opens it, signed in or not.
func publicChatInviteHandler(bank interface {
	ChatInviteFor(ctx context.Context, token string) (economy.ChatInviteView, error)
}) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Robots-Tag", "noindex")
		out, err := bank.ChatInviteFor(req.Context(), chi.URLParam(req, "token"))
		switch {
		case errors.Is(err, economy.ErrChatInviteGone):
			writeJSONErr(w, http.StatusGone, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, "the link could not be read")
		default:
			writeJSONOK(w, http.StatusOK, out)
		}
	}
}
