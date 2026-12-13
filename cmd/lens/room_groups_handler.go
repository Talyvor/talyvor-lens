package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/passkey"
)

// B68.40 — a Room's messages on its encrypted group (internal/economy/chat_room_groups.go). For the person signed in,
// by their own session, from one of their own live chat devices, as the delivery service's routes are:
//
//	POST /v1/rooms/{roomID}/chat   {"device_id", "group_id"}: the room's owner's device makes the room's group, at
//	                               epoch 0 — 201; anyone else in the room 403, anyone not in it 404, and a room that has
//	                               its group 409
//	GET  /v1/rooms/{roomID}/chat   the room's group as one of its people reads it: {group_id, epoch, admin, to_add,
//	                               to_remove} — the room's people not in it yet, and those in it who left the room with
//	                               their leaves, for an admin's device to commit; 404 for anyone not in the room, and for
//	                               a room without a group (a post there is ROOM_MESSAGES_LATER)
//
// The group's messages go through the delivery service (chat_delivery_handler.go), where it follows the room: only the
// room's owner and editors commit adding or removing others, only the room's people are added, someone who left the
// room reads and sends nothing more, and a viewer, a muted member or a locked or closed room sends no message (403).
// Logs count only.

type roomChatBank interface {
	CreateRoomChatGroup(ctx context.Context, userID, deviceID, roomID string, groupID []byte) error
	RoomChatGroup(ctx context.Context, userID, roomID string) (economy.RoomChat, error)
}

func mountRoomChatGroupRoutes(r chi.Router, bank roomChatBank) {
	r.Post("/v1/rooms/{roomID}/chat", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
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
		if err := bank.CreateRoomChatGroup(req.Context(), user, in.DeviceID, chi.URLParam(req, "roomID"), group); err != nil {
			writeChatDeliveryErr(w, err)
			return
		}
		slog.Info("room chat: group made")
		writeJSONOK(w, http.StatusCreated, map[string]any{"group_id": in.GroupID, "epoch": 0})
	}))
	r.Get("/v1/rooms/{roomID}/chat", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		out, err := bank.RoomChatGroup(req.Context(), user, chi.URLParam(req, "roomID"))
		if err != nil {
			writeChatDeliveryErr(w, err)
			return
		}
		slog.Info("room chat: read", "to_add", len(out.ToAdd), "to_remove", len(out.ToRemove))
		writeJSONOK(w, http.StatusOK, out)
	}))
}
