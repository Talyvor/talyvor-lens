package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/economy"
)

// B68.23 — people on Talyvor: handles, finding someone, contacts and blocking (internal/economy/chat_people.go). For
// the person signed in, by their own session only (chatPerson): the person and the workspace come from it, never from
// the path or the body. A person is named by their id (cp_…), never by an account.
//
//	GET    /v1/chat/me                        my handle, my name, "Identity checked" and when the handle may change
//	PUT    /v1/chat/me                        {"handle", "name"}: take a handle (both needed the first time) or change
//	                                          them; a handle changes at most once a month (409)
//	POST   /v1/chat/people/find               {"handle"} exact, or one phone number its holder lets be found by:
//	                                          {"phone_sha256"} (hex SHA-256 of its E.164 form) or {"phone"}, hashed
//	                                          at once. Answers {"people": [one]},
//	                                          each only id, name, handle and identity_checked; nobody is 404, limited
//	                                          an hour per person (429)
//	GET    /v1/chat/contacts                  contacts, asks waiting for me, asks I made, people I blocked
//	POST   /v1/chat/contacts                  {"person"}: ask them, or accept when they asked first; the asker's
//	                                          identity check must stand (403)
//	POST   /v1/chat/contacts/{personID}/accept
//	POST   /v1/chat/contacts/{personID}/decline
//	POST   /v1/chat/blocks                    {"person"}: block them; ends the contact either way
//	DELETE /v1/chat/blocks/{personID}         lift my block
//
// Logs counts only: never a handle, a name, a number or who looked for whom.

type chatPeopleBank interface {
	ChatProfile(ctx context.Context, userID string) (economy.ChatProfile, error)
	SetChatProfile(ctx context.Context, workspaceID, userID string, ch economy.ChatProfileChange) (economy.ChatProfile, error)
	FindChatPeople(ctx context.Context, workspaceID, caller, handle, phoneDigest string) ([]economy.ChatPerson, error)
	ChatContacts(ctx context.Context, caller string) (economy.ChatContacts, error)
	AskChatContact(ctx context.Context, workspaceID, caller, ref string) (string, error)
	AnswerChatContact(ctx context.Context, caller, ref string, accept bool) error
	BlockChatPerson(ctx context.Context, workspaceID, caller, ref string) error
	UnblockChatPerson(ctx context.Context, caller, ref string) error
}

func writeChatPeopleErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrChatHandle), errors.Is(err, economy.ErrChatFindQuery):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, economy.ErrChatPersonNotFound), errors.Is(err, economy.ErrChatContactNotFound), errors.Is(err, economy.ErrChatProfileNeeded):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrChatIdentityNeeded):
		writeJSONErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, economy.ErrChatHandleTaken), errors.Is(err, economy.ErrChatHandleTooSoon):
		writeJSONErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, economy.ErrChatFindBusy):
		w.Header().Set("Retry-After", "3600")
		writeJSONErr(w, http.StatusTooManyRequests, err.Error())
	default:
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
	}
}

// chatPersonBody reads {"person"} from req.
func chatPersonBody(w http.ResponseWriter, req *http.Request) (string, bool) {
	var in struct {
		Person string `json:"person"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in); err != nil || in.Person == "" {
		writeJSONErr(w, http.StatusBadRequest, `body must be {"person"}, a person's id`)
		return "", false
	}
	return in.Person, true
}

func mountChatPeopleRoutes(r chi.Router, bank chatPeopleBank) {
	r.Get("/v1/chat/me", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		p, err := bank.ChatProfile(req.Context(), user)
		if err != nil {
			writeChatPeopleErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, p)
	}))
	r.Put("/v1/chat/me", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		var in economy.ChatProfileChange
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"handle", "name"}`)
			return
		}
		p, err := bank.SetChatProfile(req.Context(), ws, user, in)
		if err != nil {
			writeChatPeopleErr(w, err)
			return
		}
		slog.Info("chat people: profile set", "workspace_id", ws)
		writeJSONOK(w, http.StatusOK, p)
	}))
	r.Post("/v1/chat/people/find", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		var in struct {
			Handle      string `json:"handle"`
			Phone       string `json:"phone"`
			PhoneSHA256 string `json:"phone_sha256"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"handle"}, {"phone_sha256"} or {"phone"}`)
			return
		}
		digest := in.PhoneSHA256
		if in.Phone != "" {
			if digest != "" || in.Handle != "" {
				writeChatPeopleErr(w, economy.ErrChatFindQuery)
				return
			}
			if digest = economy.ChatPhoneDigest(in.Phone); digest == "" {
				writeChatPeopleErr(w, economy.ErrChatFindQuery)
				return
			}
		}
		people, err := bank.FindChatPeople(req.Context(), ws, user, in.Handle, digest)
		if err != nil {
			slog.Info("chat people: find", "workspace_id", ws, "found", 0)
			writeChatPeopleErr(w, err)
			return
		}
		slog.Info("chat people: find", "workspace_id", ws, "found", len(people))
		writeJSONOK(w, http.StatusOK, map[string]any{"people": people})
	}))
	r.Get("/v1/chat/contacts", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		c, err := bank.ChatContacts(req.Context(), user)
		if err != nil {
			writeChatPeopleErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, c)
	}))
	r.Post("/v1/chat/contacts", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		person, ok := chatPersonBody(w, req)
		if !ok {
			return
		}
		status, err := bank.AskChatContact(req.Context(), ws, user, person)
		if err != nil {
			writeChatPeopleErr(w, err)
			return
		}
		slog.Info("chat people: contact asked", "workspace_id", ws, "status", status)
		writeJSONOK(w, http.StatusOK, map[string]any{"status": status})
	}))
	answer := func(accept bool) http.HandlerFunc {
		return chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
			if err := bank.AnswerChatContact(req.Context(), user, chi.URLParam(req, "personID"), accept); err != nil {
				writeChatPeopleErr(w, err)
				return
			}
			status := "declined"
			if accept {
				status = "accepted"
			}
			slog.Info("chat people: contact answered", "workspace_id", ws, "status", status)
			writeJSONOK(w, http.StatusOK, map[string]any{"status": status})
		})
	}
	r.Post("/v1/chat/contacts/{personID}/accept", answer(true))
	r.Post("/v1/chat/contacts/{personID}/decline", answer(false))
	r.Post("/v1/chat/blocks", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		person, ok := chatPersonBody(w, req)
		if !ok {
			return
		}
		if err := bank.BlockChatPerson(req.Context(), ws, user, person); err != nil {
			writeChatPeopleErr(w, err)
			return
		}
		slog.Info("chat people: blocked", "workspace_id", ws)
		writeJSONOK(w, http.StatusOK, map[string]any{"status": "blocked"})
	}))
	r.Delete("/v1/chat/blocks/{personID}", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		if err := bank.UnblockChatPerson(req.Context(), user, chi.URLParam(req, "personID")); err != nil {
			writeChatPeopleErr(w, err)
			return
		}
		slog.Info("chat people: unblocked", "workspace_id", ws)
		w.WriteHeader(http.StatusNoContent)
	}))
}
