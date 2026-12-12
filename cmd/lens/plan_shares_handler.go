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
)

// B69.4 — share a plan by link, on the pattern of chat shares (chat_shares_handler.go; internal/economy/plan_shares.go):
//
//	POST   /v1/workspaces/{wsID}/plans/{planID}/shares  {"prices", "who"}: the plan's link showing those, 201 the first
//	                                                    time; again, what it shows changes and its token stays (200)
//	GET    /v1/workspaces/{wsID}/plans/{planID}/shares  {"share": the live link, or null}
//	DELETE /v1/workspaces/{wsID}/plans/{planID}/shares  switch it off: 204, and its token answers 404 from then on
//	GET    /v1/public/plan-shares/{token}               NO CREDENTIAL, rate limited: only the fields the owner chose, or 404
//
// Only the workspace's owner (or an admin) shares, reads and switches off a link; an agent's own key is 403 and another
// workspace's plan 404. Logs ids only, never a token.

type planShares interface {
	agentPlans
	SharePlan(ctx context.Context, workspaceID, planID, sharedBy string, shows economy.PlanShareFields) (economy.PlanShare, error)
	PlanShareOf(ctx context.Context, workspaceID, planID string) (economy.PlanShare, error)
	UnsharePlan(ctx context.Context, workspaceID, planID string) error
}

func mountPlanShareRoutes(r chi.Router, bank planShares) {
	r.Post("/v1/workspaces/{wsID}/plans/{planID}/shares", planOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		var in economy.PlanShareFields
		dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"prices": true | false, "who": true | false}`)
			return
		}
		wsID, planID := chi.URLParam(req, "wsID"), chi.URLParam(req, "planID")
		var sharedBy string
		if actx := auth.GetAuthContext(req.Context()); actx != nil {
			sharedBy = actx.UserID
		}
		out, err := bank.SharePlan(req.Context(), wsID, planID, sharedBy, in)
		if err != nil {
			writePlanErr(w, err)
			return
		}
		code := http.StatusOK
		if out.CreatedAt.Equal(out.UpdatedAt) {
			code = http.StatusCreated
		}
		slog.Info("plans: shared", "workspace_id", wsID, "plan_id", planID, "prices", in.Prices, "who", in.Who)
		writeJSONOK(w, code, out)
	}))
	r.Get("/v1/workspaces/{wsID}/plans/{planID}/shares", planOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.PlanShareOf(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "planID"))
		switch {
		case errors.Is(err, economy.ErrPlanShareNotFound):
			writeJSONOK(w, http.StatusOK, map[string]any{"share": nil})
		case err != nil:
			writePlanErr(w, err)
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"share": out})
		}
	}))
	r.Delete("/v1/workspaces/{wsID}/plans/{planID}/shares", planOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		wsID, planID := chi.URLParam(req, "wsID"), chi.URLParam(req, "planID")
		err := bank.UnsharePlan(req.Context(), wsID, planID)
		switch {
		case errors.Is(err, economy.ErrPlanShareNotFound):
			writeJSONErr(w, http.StatusNotFound, "this plan has no link on")
		case err != nil:
			writePlanErr(w, err)
		default:
			slog.Info("plans: link off", "workspace_id", wsID, "plan_id", planID)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
}

// publicPlanShareHandler is GET /v1/public/plan-shares/{token}, for anyone holding the link: only what the owner chose
// the page shows. A link switched off, or never made, answers 404 with nothing else.
func publicPlanShareHandler(bank interface {
	PublicPlanShare(ctx context.Context, token string) (economy.PublicPlan, error)
}) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Robots-Tag", "noindex")
		out, err := bank.PublicPlanShare(req.Context(), chi.URLParam(req, "token"))
		switch {
		case errors.Is(err, economy.ErrPlanShareNotFound):
			writeJSONErr(w, http.StatusNotFound, "plan not found")
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, "the plan could not be read")
		default:
			writeJSONOK(w, http.StatusOK, out)
		}
	}
}
