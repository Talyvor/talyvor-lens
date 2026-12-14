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

// B68.22 — the delivery service for encrypted chats (internal/economy/chat_delivery.go): Lens stores and forwards MLS
// messages it cannot open. For the person signed in, by their own session only, from one of their own live chat
// devices (B68.21), named in the call; a group id is the MLS group id, base64url.
//
//	POST /v1/chat/groups                         {"device_id", "group_id"}: a group that device made, at epoch 0 — 201
//	POST /v1/chat/groups/{groupID}/messages      {"device_id", "message", "welcome", "media"}: an MLSMessage (a
//	                                             PrivateMessage, or a proposal or Commit as a PublicMessage), with the
//	                                             Welcome of a Commit that adds, base64url, and the ids of the media an
//	                                             application message carries (B68.24) — 201 {"seq", "epoch"}; a Commit
//	                                             for an epoch the group has left 409
//	GET  /v1/chat/groups/{groupID}/messages?device_id=&after=&limit=
//	                                             the messages after the sequence number after: asking says the device
//	                                             has those up to it, and once every member device has, they go
//	GET  /v1/chat/devices/{deviceID}/welcomes?after=
//	                                             the Welcomes in that device's mailbox after the id after
//
// B68.37: a Commit adding or removing another person's devices from a device whose person is not an admin of the chat
// answers 403, and one taking it past 250 people 409 (chat_groups_handler.go has the chat's roles and name).
//
// A device that is not a member of the group gets 403; a device that is not the person's own, live, 404; past the
// rate limit 429. Logs count only: never a ciphertext, a group, its members or who wrote to whom.

type chatDeliveryBank interface {
	CreateChatGroup(ctx context.Context, userID, deviceID string, groupID []byte) error
	PostChatMessage(ctx context.Context, userID, deviceID string, groupID, message, welcome []byte, media []string) (economy.ChatPosted, error)
	FetchChatMessages(ctx context.Context, userID, deviceID string, groupID []byte, after int64, limit int) (economy.ChatMessagePage, error)
	FetchChatWelcomes(ctx context.Context, userID, deviceID string, after int64) ([]economy.ChatWelcome, error)
}

func writeChatDeliveryErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrChatDeliveryInvalid):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, economy.ErrChatNotMember), errors.Is(err, economy.ErrChatAddRefused), errors.Is(err, economy.ErrChatNotAdmin),
		errors.Is(err, economy.ErrChatAgentNotOwner), errors.Is(err, economy.ErrChatAgentKey), errors.Is(err, economy.ErrChatAgentNoChats),
		errors.Is(err, economy.ErrChatRoomAddRefused), errors.Is(err, economy.ErrChatRoomReadOnly), errors.Is(err, economy.ErrChatRoomNotOwner):
		writeJSONErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, economy.ErrChatRoomNotFound): // B68.40
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrChatDeviceNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrChatDeviceUnproven): // B50.73
		writeJSONErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, economy.ErrChatEpoch), errors.Is(err, economy.ErrChatGroupTaken), errors.Is(err, economy.ErrChatGroupFull),
		errors.Is(err, economy.ErrChatLastAdmin), errors.Is(err, economy.ErrChatRoomLinked), errors.Is(err, economy.ErrChatRoomRoles),
		errors.Is(err, economy.ErrChatRoomLinks):
		writeJSONErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, economy.ErrChatDeliveryBusy):
		w.Header().Set("Retry-After", "60")
		writeJSONErr(w, http.StatusTooManyRequests, err.Error())
	default:
		writeJSONErr(w, http.StatusInternalServerError, "chat delivery failed")
	}
}

// mountChatDeliveryRoutes mounts the delivery service; after, when given, runs after each message a person's device
// posts, with its group (B68.76: the agent service's pass over it).
func mountChatDeliveryRoutes(r chi.Router, bank chatDeliveryBank, after ...func(groupID []byte)) {
	r.Post("/v1/chat/groups", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		var in struct {
			DeviceID string `json:"device_id"`
			GroupID  string `json:"group_id"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in)
		group, err1 := passkey.Decode64(in.GroupID)
		if err != nil || err1 != nil || in.DeviceID == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"device_id", "group_id"}, the group id base64url`)
			return
		}
		if err := bank.CreateChatGroup(req.Context(), user, in.DeviceID, group); err != nil {
			writeChatDeliveryErr(w, err)
			return
		}
		slog.Info("chat delivery: group made")
		writeJSONOK(w, http.StatusCreated, map[string]any{"epoch": 0})
	}))
	r.Post("/v1/chat/groups/{groupID}/messages", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		var in struct {
			DeviceID string   `json:"device_id"`
			Message  string   `json:"message"`
			Welcome  string   `json:"welcome"`
			Media    []string `json:"media"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 512<<10)).Decode(&in)
		group, err1 := passkey.Decode64(chi.URLParam(req, "groupID"))
		message, err2 := passkey.Decode64(in.Message)
		var welcome []byte
		var err3 error
		if in.Welcome != "" {
			welcome, err3 = passkey.Decode64(in.Welcome)
		}
		if err != nil || err1 != nil || err2 != nil || err3 != nil || in.DeviceID == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"device_id", "message", and a commit's "welcome"}, base64url`)
			return
		}
		posted, err := bank.PostChatMessage(req.Context(), user, in.DeviceID, group, message, welcome, in.Media)
		if err != nil {
			slog.Info("chat delivery: message refused", "status", "refused")
			writeChatDeliveryErr(w, err)
			return
		}
		slog.Info("chat delivery: message stored", "bytes", len(message), "added", posted.Added, "removed", posted.Removed)
		writeJSONOK(w, http.StatusCreated, posted)
		for _, fn := range after {
			fn(group)
		}
	}))
	r.Get("/v1/chat/groups/{groupID}/messages", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		q := req.URL.Query()
		group, err := passkey.Decode64(chi.URLParam(req, "groupID"))
		after, err1 := strconv.ParseInt(q.Get("after"), 10, 64)
		if q.Get("after") == "" {
			after, err1 = 0, nil
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		if err != nil || err1 != nil || q.Get("device_id") == "" {
			writeJSONErr(w, http.StatusBadRequest, "ask with ?device_id= and after= a sequence number; the group id base64url")
			return
		}
		page, err := bank.FetchChatMessages(req.Context(), user, q.Get("device_id"), group, after, limit)
		if err != nil {
			writeChatDeliveryErr(w, err)
			return
		}
		slog.Info("chat delivery: messages fetched", "messages", len(page.Messages))
		writeJSONOK(w, http.StatusOK, page)
	}))
	r.Get("/v1/chat/devices/{deviceID}/welcomes", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		after, err := strconv.ParseInt(req.URL.Query().Get("after"), 10, 64)
		if req.URL.Query().Get("after") == "" {
			after, err = 0, nil
		}
		if err != nil {
			writeJSONErr(w, http.StatusBadRequest, "after= is a welcome id")
			return
		}
		welcomes, err := bank.FetchChatWelcomes(req.Context(), user, chi.URLParam(req, "deviceID"), after)
		if err != nil {
			writeChatDeliveryErr(w, err)
			return
		}
		slog.Info("chat delivery: welcomes fetched", "welcomes", len(welcomes))
		writeJSONOK(w, http.StatusOK, map[string]any{"welcomes": welcomes})
	}))
}
