package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/storedanswers"
)

// B69.3 — plans and their items (internal/economy/agent_plans.go):
//
//	GET    /v1/workspaces/{wsID}/plans                            every agent's plans, newest first, with their items,
//	                                                              days, totals and the price for each person
//	GET    /v1/workspaces/{wsID}/plans/{planID}                   one plan
//	PATCH  /v1/workspaces/{wsID}/plans/{planID}                   {"title"}: rename it
//	PATCH  /v1/workspaces/{wsID}/plans/{planID}/items/{itemID}    {"state": "option" | "shortlisted" | "chosen"}
//	DELETE /v1/workspaces/{wsID}/plans/{planID}/items/{itemID}    take the item out
//	GET    /v1/workspaces/{wsID}/plans/{planID}/compare?a=&b=     two of its items side by side
//
// The workspace's owner (or an admin) reads and changes every plan. An agent's own key reads only its own agent's plans
// (another agent's 403) and changes none: it makes and fills them through its MCP tools (plan_create, plan_add_option).
// Anyone else is 403. A plan of another workspace answers 404. Logs ids and counts only. No money moves.

type agentPlans interface {
	keyAgents
	Plans(ctx context.Context, workspaceID, agentID string) ([]economy.Plan, error)
	GetPlan(ctx context.Context, workspaceID, planID string) (economy.Plan, error)
	RenamePlan(ctx context.Context, workspaceID, planID, title string) (economy.Plan, error)
	SetPlanItemState(ctx context.Context, workspaceID, planID, itemID, state string) (economy.Plan, error)
	RemovePlanItem(ctx context.Context, workspaceID, planID, itemID string) (economy.Plan, error)
	ComparePlanItems(ctx context.Context, workspaceID, planID, a, b string) (economy.PlanComparison, error)
}

func writePlanErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrPlanNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrPlanNotYours):
		writeJSONErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, economy.ErrPlan):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, economy.ErrPlanClosed), errors.Is(err, economy.ErrPlanLocked):
		writeJSONErr(w, http.StatusConflict, err.Error())
	default:
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
	}
}

// planReader answers the agent whose plans req may read: "" for the owner, who reads every agent's, the key's own agent
// for an agent's key; ok false (403 written) for anyone else.
func planReader(w http.ResponseWriter, req *http.Request, bank agentPlans) (agentID string, ok bool) {
	own, err := keyAgent(req, bank)
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
		return "", false
	}
	if _, owner := storedanswers.OwnerOrAdmin(req.Context()); own == "" && !owner {
		writeJSONErr(w, http.StatusForbidden, "only the workspace's owner reads its agents' plans; an agent reads its own with its own key")
		return "", false
	}
	return own, true
}

// planOwnerSide admits the owner to a route that changes a plan, and refuses an agent's own key 403.
func planOwnerSide(bank agentPlans, next http.HandlerFunc) http.HandlerFunc {
	return ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		own, err := keyAgent(req, bank)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if own != "" {
			writeJSONErr(w, http.StatusForbidden, "only the agent's owner changes a plan; an agent adds to its own with plan_add_option")
			return
		}
		next(w, req)
	})
}

func mountAgentPlanRoutes(r chi.Router, bank agentPlans) {
	// readPlan reads the route's plan for whoever may read it: an agent's key only its own agent's.
	readPlan := func(w http.ResponseWriter, req *http.Request) (economy.Plan, bool) {
		own, ok := planReader(w, req, bank)
		if !ok {
			return economy.Plan{}, false
		}
		p, err := bank.GetPlan(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "planID"))
		if err == nil && own != "" && p.AgentID != own {
			err = economy.ErrPlanNotYours
		}
		if err != nil {
			writePlanErr(w, err)
			return p, false
		}
		return p, true
	}
	r.Get("/v1/workspaces/{wsID}/plans", func(w http.ResponseWriter, req *http.Request) {
		own, ok := planReader(w, req, bank)
		if !ok {
			return
		}
		out, err := bank.Plans(req.Context(), chi.URLParam(req, "wsID"), own)
		if err != nil {
			writePlanErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"plans": out})
	})
	r.Get("/v1/workspaces/{wsID}/plans/{planID}", func(w http.ResponseWriter, req *http.Request) {
		if p, ok := readPlan(w, req); ok {
			writeJSONOK(w, http.StatusOK, p)
		}
	})
	r.Get("/v1/workspaces/{wsID}/plans/{planID}/compare", func(w http.ResponseWriter, req *http.Request) {
		if _, ok := readPlan(w, req); !ok {
			return
		}
		q := req.URL.Query()
		out, err := bank.ComparePlanItems(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "planID"), q.Get("a"), q.Get("b"))
		if err != nil {
			writePlanErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, out)
	})
	decode := func(w http.ResponseWriter, req *http.Request, into any, shape string) bool {
		dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(into); err != nil {
			writeJSONErr(w, http.StatusBadRequest, "body must be "+shape)
			return false
		}
		return true
	}
	r.Patch("/v1/workspaces/{wsID}/plans/{planID}", planOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Title string `json:"title"`
		}
		if !decode(w, req, &in, `{"title"}`) {
			return
		}
		out, err := bank.RenamePlan(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "planID"), in.Title)
		if err != nil {
			writePlanErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, out)
	}))
	r.Patch("/v1/workspaces/{wsID}/plans/{planID}/items/{itemID}", planOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			State string `json:"state"`
		}
		if !decode(w, req, &in, `{"state": "option" | "shortlisted" | "chosen"}`) {
			return
		}
		wsID, planID := chi.URLParam(req, "wsID"), chi.URLParam(req, "planID")
		out, err := bank.SetPlanItemState(req.Context(), wsID, planID, chi.URLParam(req, "itemID"), in.State)
		if err != nil {
			writePlanErr(w, err)
			return
		}
		slog.Info("plans: item state", "workspace_id", wsID, "plan_id", planID, "state", in.State, "items", len(out.Items))
		writeJSONOK(w, http.StatusOK, out)
	}))
	r.Delete("/v1/workspaces/{wsID}/plans/{planID}/items/{itemID}", planOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		wsID, planID := chi.URLParam(req, "wsID"), chi.URLParam(req, "planID")
		out, err := bank.RemovePlanItem(req.Context(), wsID, planID, chi.URLParam(req, "itemID"))
		if err != nil {
			writePlanErr(w, err)
			return
		}
		slog.Info("plans: item removed", "workspace_id", wsID, "plan_id", planID, "items", len(out.Items))
		writeJSONOK(w, http.StatusOK, out)
	}))
}
