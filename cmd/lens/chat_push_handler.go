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

// B68.26 — a push for a new chat message that carries no content (internal/economy/chat_push.go). For the person
// signed in, by their own session only, on one of their own live chat devices (B68.21).
//
//	PUT /v1/chat/devices/{deviceID}/push   {"platform", "token", "off"}: the device's push token ("ios" or "android";
//	                                       an empty token removes it) and whether chat pushes are off — 200
//	                                       {"platform", "has_token", "on"}
//	PUT /v1/chat/devices/{deviceID}/muted  {"groups"}: the chats the device muted, by MLS group id, base64url, in place
//	                                       of the ones before — 200 {"muted"}
//
// A device that is not the person's own, live, 404. Logs count only: never a token or a group.

type chatPushBank interface {
	SetChatDevicePush(ctx context.Context, userID, deviceID, platform, token string, off bool) (economy.ChatPushSettings, error)
	SetChatMutedGroups(ctx context.Context, userID, deviceID string, groups [][]byte) (int, error)
}

func mountChatPushRoutes(r chi.Router, bank chatPushBank) {
	r.Put("/v1/chat/devices/{deviceID}/push", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		var in struct {
			Platform string `json:"platform"`
			Token    string `json:"token"`
			Off      bool   `json:"off"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 8<<10)).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"platform", "token", "off"}`)
			return
		}
		settings, err := bank.SetChatDevicePush(req.Context(), user, chi.URLParam(req, "deviceID"), in.Platform, in.Token, in.Off)
		if err != nil {
			writeChatDeliveryErr(w, err)
			return
		}
		slog.Info("chat push: device set", "has_token", settings.HasToken, "on", settings.On)
		writeJSONOK(w, http.StatusOK, settings)
	}))
	r.Put("/v1/chat/devices/{deviceID}/muted", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		var in struct {
			Groups []string `json:"groups"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 256<<10)).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"groups"}, group ids base64url`)
			return
		}
		groups := make([][]byte, 0, len(in.Groups))
		for _, g := range in.Groups {
			id, err := passkey.Decode64(g)
			if err != nil || len(id) == 0 {
				writeJSONErr(w, http.StatusBadRequest, `body must be {"groups"}, group ids base64url`)
				return
			}
			groups = append(groups, id)
		}
		n, err := bank.SetChatMutedGroups(req.Context(), user, chi.URLParam(req, "deviceID"), groups)
		if err != nil {
			writeChatDeliveryErr(w, err)
			return
		}
		slog.Info("chat push: muted set", "muted", n)
		writeJSONOK(w, http.StatusOK, map[string]any{"muted": n})
	}))
}
