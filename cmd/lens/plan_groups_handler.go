package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/passkey"
)

// B69.10 — a plan in a group, shown to its members, locked by the owner (internal/economy/plan_groups.go):
//
//	POST   /v1/workspaces/{wsID}/plans/{planID}/groups            {"group_id"}: share it into an encrypted group its
//	                                                              agent and the agent's owner are both in (201; again 200)
//	GET    /v1/workspaces/{wsID}/plans/{planID}/groups            {"groups": the groups it is shared into}
//	DELETE /v1/workspaces/{wsID}/plans/{planID}/groups/{groupID}  take it out of one: 204
//	POST   /v1/workspaces/{wsID}/plans/{planID}/lock              lock its items and prices until the earliest time a
//	                                                              chosen price holds until
//	DELETE /v1/workspaces/{wsID}/plans/{planID}/lock              unlock it
//	GET    /v1/chat/groups/{groupID}/plans?device_id=             a member's device: the plans shared into the chat
//	GET    /v1/chat/groups/{groupID}/plans/{planID}?device_id=    one of them
//
// Only the workspace's owner (or an admin) shares, locks and unlocks; an agent's own key is 403 (it shares with
// plan_share_to_group), and another workspace's plan 404. A group the plan's agent or its owner is not in is 403. A
// member reads only GroupPlan's fields; a device that is not a live member of the chat, or a plan not shared there,
// is 404. Logs ids and counts only, never a group.

type planGroups interface {
	agentPlans
	SharePlanToGroup(ctx context.Context, workspaceID, agentID, planID string, groupID []byte, sharedBy string) (economy.PlanGroupShare, error)
	UnsharePlanFromGroup(ctx context.Context, workspaceID, planID string, groupID []byte, by string) error
	PlanGroups(ctx context.Context, workspaceID, planID string) ([]economy.PlanGroupShare, error)
	LockPlan(ctx context.Context, workspaceID, planID, by string) (economy.Plan, error)
	UnlockPlan(ctx context.Context, workspaceID, planID, by string) (economy.Plan, error)
	GroupPlans(ctx context.Context, userID, deviceID string, groupID []byte, planID string) ([]economy.GroupPlan, error)
}

func writePlanGroupErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrPlanNotInGroup):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrChatNotMember), errors.Is(err, economy.ErrChatAgentNotOwner):
		writeJSONErr(w, http.StatusForbidden, "share a plan only into a chat its agent and the agent's owner are both in")
	default:
		writePlanErr(w, err)
	}
}

func mountPlanGroupRoutes(r chi.Router, bank planGroups) {
	who := func(req *http.Request) string {
		if actx := auth.GetAuthContext(req.Context()); actx != nil {
			return actx.UserID
		}
		return ""
	}
	r.Post("/v1/workspaces/{wsID}/plans/{planID}/groups", planOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			GroupID string `json:"group_id"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"group_id"}, the group id base64url`)
			return
		}
		group, err := passkey.Decode64(in.GroupID)
		if err != nil || len(group) == 0 {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"group_id"}, the group id base64url`)
			return
		}
		wsID, planID := chi.URLParam(req, "wsID"), chi.URLParam(req, "planID")
		before, err := bank.PlanGroups(req.Context(), wsID, planID)
		if err != nil {
			writePlanGroupErr(w, err)
			return
		}
		out, err := bank.SharePlanToGroup(req.Context(), wsID, "", planID, group, who(req))
		if err != nil {
			writePlanGroupErr(w, err)
			return
		}
		code := http.StatusCreated
		for _, g := range before {
			if g.GroupID == out.GroupID {
				code = http.StatusOK
			}
		}
		slog.Info("plans: shared into a group", "workspace_id", wsID, "plan_id", planID)
		writeJSONOK(w, code, out)
	}))
	r.Get("/v1/workspaces/{wsID}/plans/{planID}/groups", planOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.PlanGroups(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "planID"))
		if err != nil {
			writePlanGroupErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"groups": out})
	}))
	r.Delete("/v1/workspaces/{wsID}/plans/{planID}/groups/{groupID}", planOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		group, err := passkey.Decode64(chi.URLParam(req, "groupID"))
		if err != nil {
			writeJSONErr(w, http.StatusBadRequest, "the group id base64url")
			return
		}
		wsID, planID := chi.URLParam(req, "wsID"), chi.URLParam(req, "planID")
		if err := bank.UnsharePlanFromGroup(req.Context(), wsID, planID, group, who(req)); err != nil {
			writePlanGroupErr(w, err)
			return
		}
		slog.Info("plans: taken out of a group", "workspace_id", wsID, "plan_id", planID)
		w.WriteHeader(http.StatusNoContent)
	}))
	lock := func(on bool) http.HandlerFunc {
		return planOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
			wsID, planID := chi.URLParam(req, "wsID"), chi.URLParam(req, "planID")
			var p economy.Plan
			var err error
			if on {
				p, err = bank.LockPlan(req.Context(), wsID, planID, who(req))
			} else {
				p, err = bank.UnlockPlan(req.Context(), wsID, planID, who(req))
			}
			if err != nil {
				writePlanGroupErr(w, err)
				return
			}
			slog.Info("plans: lock", "workspace_id", wsID, "plan_id", planID, "locked", p.Locked != nil)
			writeJSONOK(w, http.StatusOK, p)
		})
	}
	r.Post("/v1/workspaces/{wsID}/plans/{planID}/lock", lock(true))
	r.Delete("/v1/workspaces/{wsID}/plans/{planID}/lock", lock(false))

	read := func(w http.ResponseWriter, req *http.Request, user, planID string) ([]economy.GroupPlan, bool) {
		group, err := passkey.Decode64(chi.URLParam(req, "groupID"))
		device := req.URL.Query().Get("device_id")
		if err != nil || device == "" {
			writeJSONErr(w, http.StatusBadRequest, "ask with ?device_id=; the group id base64url")
			return nil, false
		}
		out, err := bank.GroupPlans(req.Context(), user, device, group, planID)
		if errors.Is(err, economy.ErrPlanNotInGroup) {
			writeJSONErr(w, http.StatusNotFound, err.Error())
			return nil, false
		}
		if err != nil {
			writeChatDeliveryErr(w, err)
			return nil, false
		}
		return out, true
	}
	r.Get("/v1/chat/groups/{groupID}/plans", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		if out, ok := read(w, req, user, ""); ok {
			slog.Info("plans: a group's plans read", "plans", len(out))
			writeJSONOK(w, http.StatusOK, map[string]any{"plans": out})
		}
	}))
	r.Get("/v1/chat/groups/{groupID}/plans/{planID}", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		if out, ok := read(w, req, user, chi.URLParam(req, "planID")); ok {
			writeJSONOK(w, http.StatusOK, out[0])
		}
	}))
}
