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

// B68.37 — encrypted groups with admins (internal/economy/chat_groups.go), on B68.22's delivery service. For the person
// signed in, from one of their own live chat devices that is a live member of the chat, named in the call; a group id
// is the MLS group id, base64url, and a person is their chat profile's id (cp_…).
//
//	GET  /v1/chat/groups/{groupID}?device_id=    the chat: its sealed name and picture, and its people with their roles
//	GET  /v1/chat/groups/{groupID}/devices?device_id=
//	                                             B68.85: its live member devices, each with its person (or its agent and
//	                                             owner), credential and signature key, base64url, for the phone to trust
//	                                             before it joins or merges; limited as the key directory is (429)
//	GET  /v1/chat/groups/{groupID}/events?device_id=&after=
//	                                             its membership events (added, removed, left, made_admin, made_member)
//	                                             after the id after, from the one that added the device on
//	POST /v1/chat/groups/{groupID}/roles         {"device_id", "person", "role"}: an admin makes one of the chat's
//	                                             people an admin or a member; the last admin is never made a member (409)
//	PUT  /v1/chat/groups/{groupID}/profile       {"device_id", "name", "picture"}: an admin keeps the chat's name and
//	                                             picture, sealed by the members' app, base64url; empty clears
//	POST /v1/chat/groups/{groupID}/agents        {"device_id", "agent_id", "who_may_ask"}: B68.39, an agent's owner, a
//	                                             member, makes it ready to add: its device, its "AI agent" credential and
//	                                             a key package their device adds with a Commit (201); someone else's agent
//	                                             is 403. B68.102: it joins pending; an owner who is an admin may approve
//	                                             it here with who_may_ask everyone or owner (403 from a member)
//	PUT  /v1/chat/groups/{groupID}/agents/{agentID}
//	                                             {"device_id", "who_may_ask"}: B68.102, an admin sets who may ask one of
//	                                             the chat's agents: everyone, owner (only its owner) or pending; a member
//	                                             is 403, an agent not in the chat 404. GET of the chat names it per agent
//
// A device that is not a live member gets 403, and so does a member's device doing what only an admin's may. Logs count
// only: never a group, its people or who did what.

type chatGroupBank interface {
	ReadChatGroup(ctx context.Context, userID, deviceID string, groupID []byte) (economy.ChatGroup, error)
	ReadChatGroupDevices(ctx context.Context, workspaceID, userID, deviceID string, groupID []byte) ([]economy.ChatGroupDevice, error)
	FetchChatGroupEvents(ctx context.Context, userID, deviceID string, groupID []byte, after int64) ([]economy.ChatGroupEvent, error)
	SetChatGroupRole(ctx context.Context, userID, deviceID string, groupID []byte, person, role string) error
	SetChatGroupProfile(ctx context.Context, userID, deviceID string, groupID, name, picture []byte) error
	AddChatAgent(ctx context.Context, workspaceID, userID, deviceID string, groupID []byte, agentID, whoMayAsk string) (economy.ChatAgentAdd, error)
	SetChatGroupAgentAsk(ctx context.Context, userID, deviceID string, groupID []byte, agentID, whoMayAsk string) error
}

func mountChatGroupRoutes(r chi.Router, bank chatGroupBank) {
	r.Get("/v1/chat/groups/{groupID}", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		group, err := passkey.Decode64(chi.URLParam(req, "groupID"))
		device := req.URL.Query().Get("device_id")
		if err != nil || device == "" {
			writeJSONErr(w, http.StatusBadRequest, "ask with ?device_id=; the group id base64url")
			return
		}
		g, err := bank.ReadChatGroup(req.Context(), user, device, group)
		if err != nil {
			writeChatDeliveryErr(w, err)
			return
		}
		slog.Info("chat groups: chat read", "people", len(g.People))
		writeJSONOK(w, http.StatusOK, g)
	}))
	r.Get("/v1/chat/groups/{groupID}/devices", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		group, err := passkey.Decode64(chi.URLParam(req, "groupID"))
		device := req.URL.Query().Get("device_id")
		if err != nil || device == "" {
			writeJSONErr(w, http.StatusBadRequest, "ask with ?device_id=; the group id base64url")
			return
		}
		devices, err := bank.ReadChatGroupDevices(req.Context(), ws, user, device, group)
		if errors.Is(err, economy.ErrChatDirectoryBusy) {
			writeChatDeviceErr(w, err)
			return
		}
		if err != nil {
			writeChatDeliveryErr(w, err)
			return
		}
		slog.Info("chat groups: member devices read", "devices", len(devices))
		writeJSONOK(w, http.StatusOK, map[string]any{"devices": devices})
	}))
	r.Get("/v1/chat/groups/{groupID}/events", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		q := req.URL.Query()
		group, err := passkey.Decode64(chi.URLParam(req, "groupID"))
		after, err1 := strconv.ParseInt(q.Get("after"), 10, 64)
		if q.Get("after") == "" {
			after, err1 = 0, nil
		}
		if err != nil || err1 != nil || q.Get("device_id") == "" {
			writeJSONErr(w, http.StatusBadRequest, "ask with ?device_id= and after= an event id; the group id base64url")
			return
		}
		events, err := bank.FetchChatGroupEvents(req.Context(), user, q.Get("device_id"), group, after)
		if err != nil {
			writeChatDeliveryErr(w, err)
			return
		}
		slog.Info("chat groups: events fetched", "events", len(events))
		writeJSONOK(w, http.StatusOK, map[string]any{"events": events})
	}))
	r.Post("/v1/chat/groups/{groupID}/roles", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		var in struct {
			DeviceID string `json:"device_id"`
			Person   string `json:"person"`
			Role     string `json:"role"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in)
		group, err1 := passkey.Decode64(chi.URLParam(req, "groupID"))
		if err != nil || err1 != nil || in.DeviceID == "" || in.Person == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"device_id", "person", "role"}, the role admin or member`)
			return
		}
		if err := bank.SetChatGroupRole(req.Context(), user, in.DeviceID, group, in.Person, in.Role); err != nil {
			writeChatDeliveryErr(w, err)
			return
		}
		slog.Info("chat groups: role changed")
		writeJSONOK(w, http.StatusOK, map[string]any{"person": in.Person, "role": in.Role})
	}))
	r.Put("/v1/chat/groups/{groupID}/profile", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		var in struct {
			DeviceID string `json:"device_id"`
			Name     string `json:"name"`
			Picture  string `json:"picture"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 128<<10)).Decode(&in)
		group, err1 := passkey.Decode64(chi.URLParam(req, "groupID"))
		name, err2 := passkey.Decode64(in.Name)
		picture, err3 := passkey.Decode64(in.Picture)
		if err != nil || err1 != nil || err2 != nil || err3 != nil || in.DeviceID == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"device_id", "name", "picture"}, sealed, base64url`)
			return
		}
		if err := bank.SetChatGroupProfile(req.Context(), user, in.DeviceID, group, name, picture); err != nil {
			writeChatDeliveryErr(w, err)
			return
		}
		slog.Info("chat groups: name and picture kept", "bytes", len(name)+len(picture))
		writeJSONOK(w, http.StatusOK, map[string]any{"kept": true})
	}))
	r.Post("/v1/chat/groups/{groupID}/agents", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		var in struct {
			DeviceID  string `json:"device_id"`
			AgentID   string `json:"agent_id"`
			WhoMayAsk string `json:"who_may_ask"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in)
		group, err1 := passkey.Decode64(chi.URLParam(req, "groupID"))
		if err != nil || err1 != nil || in.DeviceID == "" || in.AgentID == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"device_id", "agent_id"}; the group id base64url`)
			return
		}
		out, err := bank.AddChatAgent(req.Context(), ws, user, in.DeviceID, group, in.AgentID, in.WhoMayAsk)
		switch {
		case errors.Is(err, economy.ErrAgentNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
			return
		case errors.Is(err, economy.ErrChatAgentInChat):
			writeJSONErr(w, http.StatusConflict, err.Error())
			return
		case errors.Is(err, economy.ErrChatAgentNoCustody):
			writeJSONErr(w, http.StatusServiceUnavailable, err.Error())
			return
		case err != nil:
			writeChatDeliveryErr(w, err)
			return
		}
		slog.Info("chat groups: an agent made ready to add")
		writeJSONOK(w, http.StatusCreated, out)
	}))
	r.Put("/v1/chat/groups/{groupID}/agents/{agentID}", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		var in struct {
			DeviceID  string `json:"device_id"`
			WhoMayAsk string `json:"who_may_ask"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in)
		group, err1 := passkey.Decode64(chi.URLParam(req, "groupID"))
		if err != nil || err1 != nil || in.DeviceID == "" || in.WhoMayAsk == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"device_id", "who_may_ask"}, who_may_ask everyone, owner or pending`)
			return
		}
		agent := chi.URLParam(req, "agentID")
		err = bank.SetChatGroupAgentAsk(req.Context(), user, in.DeviceID, group, agent, in.WhoMayAsk)
		if errors.Is(err, economy.ErrAgentNotFound) {
			writeJSONErr(w, http.StatusNotFound, "that agent is not in this chat")
			return
		}
		if err != nil {
			writeChatDeliveryErr(w, err)
			return
		}
		slog.Info("chat groups: who may ask an agent set")
		writeJSONOK(w, http.StatusOK, map[string]any{"agent_id": agent, "who_may_ask": in.WhoMayAsk})
	}))
}
