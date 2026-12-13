package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/calls"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/passkey"
)

// B68.48 — whether calls in Talyvor Chat are on (internal/calls). B68.49 — calls, only for a chat's member devices
// (internal/economy/chat_calls.go). For the person signed in, by their own session, from one of their own live chat
// devices (B68.21) that is a member of the chat (B68.22); a group id is the MLS group id, base64url.
//
//	GET  /v1/chat/calls                         200 {"on": true, "url"} when the switch is on and the media server
//	                                            answers; otherwise 200 {"on": false, "message": "Calls aren't on yet."}
//	POST /v1/chat/calls                         {"device_id", "group_id"}: start a call and ring the chat's other
//	                                            devices — 201 {"call", "url", "token", "expires_at"}
//	POST /v1/chat/calls/{callID}/join           {"device_id"}: join while it rings, or once answered until it ends —
//	                                            200 {"call", "url", "token", "expires_at"}; ended or rung out 410
//	POST /v1/chat/calls/{callID}/end            {"device_id"}: end it — 200 the call
//	GET  /v1/chat/groups/{groupID}/calls?device_id=
//	                                            the chat's last 100 calls, newest first, for "Missed call" lines
//	PUT  /v1/chat/devices/{deviceID}/voip       {"token"}: an iPhone's PushKit VoIP token, which its calls ring on;
//	                                            "" removes it — 200 {"has_token"}
//
// Every route naming a device needs that device's session token (B50.73). A call's token lets one device join the
// call's one room within 60 seconds, publishing and subscribing audio, video and data and nothing else. A device that
// is not a member of the chat gets 403, and so does a call no one in the chat can take (everyone else blocked the
// caller); a device that is not the person's own, live, 404; with calls off 503 "Calls aren't on yet." Logs count only:
// never a chat, a device or who called whom.

type chatCallBank interface {
	StartChatCall(ctx context.Context, userID, deviceID string, groupID []byte) (economy.ChatCall, error)
	JoinChatCall(ctx context.Context, userID, deviceID, callID string) (economy.ChatCall, error)
	EndChatCall(ctx context.Context, userID, deviceID, callID string) (economy.ChatCall, error)
	ChatCalls(ctx context.Context, userID, deviceID string, groupID []byte) ([]economy.ChatCall, error)
	SetChatDeviceVoIP(ctx context.Context, userID, deviceID, token string) error
}

func writeChatCallErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrChatCallRefused):
		writeJSONErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, economy.ErrChatCallOver):
		writeJSONErr(w, http.StatusGone, err.Error())
	default:
		writeChatDeliveryErr(w, err)
	}
}

func mountChatCallRoutes(r chi.Router, server calls.Server, bank chatCallBank) {
	r.Get("/v1/chat/calls", chatPerson(func(w http.ResponseWriter, req *http.Request, _, _ string) {
		writeJSONOK(w, http.StatusOK, server.Status(req.Context()))
	}))
	// token answers the call with deviceID's token for it, to join at url.
	token := func(w http.ResponseWriter, code int, call economy.ChatCall, deviceID, url string) {
		tok, expires, err := server.Token(call.ID, deviceID, time.Now())
		if err != nil {
			writeJSONErr(w, http.StatusServiceUnavailable, calls.NotOn)
			return
		}
		writeJSONOK(w, code, map[string]any{"call": call, "url": url, "token": tok, "expires_at": expires})
	}
	deviceBody := func(w http.ResponseWriter, req *http.Request) (string, bool) {
		var in struct {
			DeviceID string `json:"device_id"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in); err != nil || in.DeviceID == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"device_id"}`)
			return "", false
		}
		return in.DeviceID, true
	}
	r.Post("/v1/chat/calls", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		var in struct {
			DeviceID string `json:"device_id"`
			GroupID  string `json:"group_id"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in)
		group, err1 := passkey.Decode64(in.GroupID)
		if err != nil || err1 != nil || in.DeviceID == "" || len(group) == 0 {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"device_id", "group_id"}, the group id base64url`)
			return
		}
		on := server.Status(req.Context())
		if !on.On {
			writeJSONErr(w, http.StatusServiceUnavailable, calls.NotOn)
			return
		}
		call, err := bank.StartChatCall(req.Context(), user, in.DeviceID, group)
		if err != nil {
			slog.Info("chat calls: call refused", "status", "refused")
			writeChatCallErr(w, err)
			return
		}
		slog.Info("chat calls: call started")
		token(w, http.StatusCreated, call, in.DeviceID, on.URL)
	}))
	r.Post("/v1/chat/calls/{callID}/join", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		device, ok := deviceBody(w, req)
		if !ok {
			return
		}
		on := server.Status(req.Context())
		if !on.On {
			writeJSONErr(w, http.StatusServiceUnavailable, calls.NotOn)
			return
		}
		call, err := bank.JoinChatCall(req.Context(), user, device, chi.URLParam(req, "callID"))
		if err != nil {
			writeChatCallErr(w, err)
			return
		}
		slog.Info("chat calls: call joined")
		token(w, http.StatusOK, call, device, on.URL)
	}))
	r.Post("/v1/chat/calls/{callID}/end", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		device, ok := deviceBody(w, req)
		if !ok {
			return
		}
		call, err := bank.EndChatCall(req.Context(), user, device, chi.URLParam(req, "callID"))
		if err != nil {
			writeChatCallErr(w, err)
			return
		}
		slog.Info("chat calls: call ended", "answered", call.Answered)
		writeJSONOK(w, http.StatusOK, call)
	}))
	r.Get("/v1/chat/groups/{groupID}/calls", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		group, err := passkey.Decode64(chi.URLParam(req, "groupID"))
		device := req.URL.Query().Get("device_id")
		if err != nil || device == "" {
			writeJSONErr(w, http.StatusBadRequest, "the group id must be base64url, with ?device_id=")
			return
		}
		list, err := bank.ChatCalls(req.Context(), user, device, group)
		if err != nil {
			writeChatCallErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"calls": list})
	}))
	r.Put("/v1/chat/devices/{deviceID}/voip", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		var in struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"token"}`)
			return
		}
		if err := bank.SetChatDeviceVoIP(req.Context(), user, chi.URLParam(req, "deviceID"), in.Token); err != nil {
			writeChatCallErr(w, err)
			return
		}
		slog.Info("chat calls: voip token set", "has_token", in.Token != "")
		writeJSONOK(w, http.StatusOK, map[string]any{"has_token": in.Token != ""})
	}))
}
