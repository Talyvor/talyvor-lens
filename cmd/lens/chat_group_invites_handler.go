package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/passkey"
)

// B68.38 — invite links for encrypted groups (internal/economy/chat_group_invites.go). For the person signed in. The
// group routes are for an admin's live member device, named in the call; the link's token travels in a body, never a
// path, so no request log ever holds one.
//
//	POST   /v1/chat/groups/{groupID}/invites            {"device_id", "days", "uses"}: a link lasting days (at most 30,
//	                                                    30 when 0) for uses people (1 when 0, at most the chat's free
//	                                                    places); its token is shown this once
//	GET    /v1/chat/groups/{groupID}/invites?device_id= the chat's live links, without their tokens
//	DELETE /v1/chat/groups/{groupID}/invites/{inviteID}?device_id=
//	                                                    switches a link off at once
//	GET    /v1/chat/groups/{groupID}/join-requests?device_id=
//	                                                    the asks to join waiting: each person's id, name and handle
//	POST   /v1/chat/groups/{groupID}/join-requests/{requestID}/decline {"device_id"}
//	POST   /v1/chat/invites/open                        {"token"}: the chat's member count and the inviter's name only
//	POST   /v1/chat/invites/join                        {"token"}: asks to join; an admin's device then adds them
//
// A link that is not live answers 404, as does one whose inviter blocked the caller or was blocked by them. Logs count
// only: never a token, a group or a person.

type chatGroupInviteBank interface {
	CreateChatGroupInvite(ctx context.Context, userID, deviceID string, groupID []byte, days, uses int) (economy.ChatGroupInvite, error)
	ChatGroupInvites(ctx context.Context, userID, deviceID string, groupID []byte) ([]economy.ChatGroupInvite, error)
	SwitchOffChatGroupInvite(ctx context.Context, userID, deviceID string, groupID []byte, inviteID int64) error
	ChatJoinRequests(ctx context.Context, userID, deviceID string, groupID []byte) ([]economy.ChatJoinRequest, error)
	DeclineChatJoinRequest(ctx context.Context, userID, deviceID string, groupID []byte, requestID int64) error
	OpenChatInvite(ctx context.Context, userID, token string) (economy.ChatInvitePreview, error)
	JoinChatByInvite(ctx context.Context, userID, token string) error
}

func writeChatInviteErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrChatInviteNotFound), errors.Is(err, economy.ErrChatJoinRequestNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrChatIdentityNeeded), errors.Is(err, economy.ErrChatProfileNeeded):
		writeJSONErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, economy.ErrChatInviteInGroup):
		writeJSONErr(w, http.StatusConflict, err.Error())
	default:
		writeChatDeliveryErr(w, err)
	}
}

// chatInviteToken reads {"token"} from req.
func chatInviteToken(w http.ResponseWriter, req *http.Request) (string, bool) {
	var in struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in); err != nil || in.Token == "" {
		writeJSONErr(w, http.StatusBadRequest, `body must be {"token"}, the invite link's token`)
		return "", false
	}
	return in.Token, true
}

func mountChatGroupInviteRoutes(r chi.Router, bank chatGroupInviteBank) {
	r.Post("/v1/chat/groups/{groupID}/invites", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		var in struct {
			DeviceID string `json:"device_id"`
			Days     int    `json:"days"`
			Uses     int    `json:"uses"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in)
		group, err1 := passkey.Decode64(chi.URLParam(req, "groupID"))
		if err != nil || err1 != nil || in.DeviceID == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"device_id", "days", "uses"}; the group id base64url`)
			return
		}
		inv, err := bank.CreateChatGroupInvite(req.Context(), user, in.DeviceID, group, in.Days, in.Uses)
		if err != nil {
			writeChatInviteErr(w, err)
			return
		}
		slog.Info("chat invites: link made", "uses", inv.Uses)
		writeJSONOK(w, http.StatusCreated, inv)
	}))
	r.Get("/v1/chat/groups/{groupID}/invites", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		group, err := passkey.Decode64(chi.URLParam(req, "groupID"))
		device := req.URL.Query().Get("device_id")
		if err != nil || device == "" {
			writeJSONErr(w, http.StatusBadRequest, "ask with ?device_id=; the group id base64url")
			return
		}
		invites, err := bank.ChatGroupInvites(req.Context(), user, device, group)
		if err != nil {
			writeChatInviteErr(w, err)
			return
		}
		slog.Info("chat invites: links listed", "links", len(invites))
		writeJSONOK(w, http.StatusOK, map[string]any{"invites": invites})
	}))
	r.Delete("/v1/chat/groups/{groupID}/invites/{inviteID}", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		group, err := passkey.Decode64(chi.URLParam(req, "groupID"))
		id, err1 := strconv.ParseInt(chi.URLParam(req, "inviteID"), 10, 64)
		device := req.URL.Query().Get("device_id")
		if err != nil || err1 != nil || device == "" {
			writeJSONErr(w, http.StatusBadRequest, "ask with ?device_id=; the group id base64url and the link's id a number")
			return
		}
		if err := bank.SwitchOffChatGroupInvite(req.Context(), user, device, group, id); err != nil {
			writeChatInviteErr(w, err)
			return
		}
		slog.Info("chat invites: link switched off")
		writeJSONOK(w, http.StatusOK, map[string]any{"switched_off": true})
	}))
	r.Get("/v1/chat/groups/{groupID}/join-requests", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		group, err := passkey.Decode64(chi.URLParam(req, "groupID"))
		device := req.URL.Query().Get("device_id")
		if err != nil || device == "" {
			writeJSONErr(w, http.StatusBadRequest, "ask with ?device_id=; the group id base64url")
			return
		}
		asks, err := bank.ChatJoinRequests(req.Context(), user, device, group)
		if err != nil {
			writeChatInviteErr(w, err)
			return
		}
		slog.Info("chat invites: asks to join listed", "asks", len(asks))
		writeJSONOK(w, http.StatusOK, map[string]any{"requests": asks})
	}))
	r.Post("/v1/chat/groups/{groupID}/join-requests/{requestID}/decline", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		var in struct {
			DeviceID string `json:"device_id"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in)
		group, err1 := passkey.Decode64(chi.URLParam(req, "groupID"))
		id, err2 := strconv.ParseInt(chi.URLParam(req, "requestID"), 10, 64)
		if err != nil || err1 != nil || err2 != nil || in.DeviceID == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"device_id"}; the group id base64url and the ask's id a number`)
			return
		}
		if err := bank.DeclineChatJoinRequest(req.Context(), user, in.DeviceID, group, id); err != nil {
			writeChatInviteErr(w, err)
			return
		}
		slog.Info("chat invites: ask to join declined")
		writeJSONOK(w, http.StatusOK, map[string]any{"declined": true})
	}))
	r.Post("/v1/chat/invites/open", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		token, ok := chatInviteToken(w, req)
		if !ok {
			return
		}
		preview, err := bank.OpenChatInvite(req.Context(), user, token)
		if err != nil {
			writeChatInviteErr(w, err)
			return
		}
		slog.Info("chat invites: link opened")
		writeJSONOK(w, http.StatusOK, preview)
	}))
	r.Post("/v1/chat/invites/join", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		token, ok := chatInviteToken(w, req)
		if !ok {
			return
		}
		if err := bank.JoinChatByInvite(req.Context(), user, token); err != nil {
			writeChatInviteErr(w, err)
			return
		}
		slog.Info("chat invites: asked to join")
		writeJSONOK(w, http.StatusAccepted, map[string]any{"status": "waiting"})
	}))
}
