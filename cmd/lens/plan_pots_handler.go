package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/passkey"
)

// B69.11 — the plan's pot: shares held in each payer's own account until the owner's yes books the plan
// (internal/economy/plan_pots.go):
//
//	POST /v1/workspaces/{wsID}/plans/{planID}/pot          {group_id, due_at, split, items, amounts}: the owner opens
//	                                                       the pot of a plan they locked, in a group it is shared into (201)
//	GET  /v1/workspaces/{wsID}/plans/{planID}/pot          the pot: its total, split, due date and who has paid
//	PUT  /v1/workspaces/{wsID}/plans/{planID}/pot/split    {split, items, amounts}: split it again, before anyone paid
//	POST /v1/workspaces/{wsID}/plans/{planID}/pot/cancel   cancel the plan and give back everything its pot holds
//	GET  /v1/chat/groups/{groupID}/plans/{planID}/pot      one of the group's people reads it: who has paid, never a balance
//	POST /v1/chat/groups/{groupID}/plans/{planID}/pot/challenge  {account_id, amount_minor, currency}: the challenge their
//	                                                       share's payment is signed over, naming the plan, share and amount
//	POST /v1/chat/groups/{groupID}/plans/{planID}/pot/pay  {…, assertion}: hold their share in their own account (201;
//	                                                       a share already paid moves nothing more: 200)
//
// Only the workspace's owner (or an admin) opens, splits and cancels; an agent's own key is 403, another workspace's
// plan 404. A share is paid by its person from the account they are signed in to, never with a key; someone not in
// the group, or a plan not shared there, is 404. Logs ids and counts only.

type planPots interface {
	agentPlans
	OpenPlanPot(ctx context.Context, workspaceID, planID, by string, groupID []byte, dueAt *time.Time, in economy.PlanPotSplit) (economy.PlanPot, error)
	SetPlanPotSplit(ctx context.Context, workspaceID, planID string, in economy.PlanPotSplit) (economy.PlanPot, error)
	PlanPotOf(ctx context.Context, workspaceID, planID string) (economy.PlanPot, error)
	CancelPlanPot(ctx context.Context, workspaceID, planID string) (economy.PlanPot, error)
	GroupPlanPot(ctx context.Context, userID string, groupID []byte, planID string) (economy.PlanPot, error)
	PlanShareChallenge(ctx context.Context, payerWS, userID string, groupID []byte, planID string, in economy.PlanSharePayment) (string, []string, economy.PlanPotShare, error)
	PayPlanShare(ctx context.Context, payerWS, userID string, groupID []byte, planID string, in economy.PlanSharePayment, a *passkey.Assertion) (economy.PlanPotShare, bool, error)
}

func writePlanPotErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrPlanPot):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, economy.ErrPlanPotNotFound), errors.Is(err, economy.ErrPlanNotInGroup), errors.Is(err, economy.ErrPlanNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrPlanPotClosed), errors.Is(err, economy.ErrPlanPotUnpaid), errors.Is(err, economy.ErrPlanClosed):
		writeJSONErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, economy.ErrPlanNotYours):
		writeJSONErr(w, http.StatusForbidden, err.Error())
	default:
		writePersonPaymentErr(w, err)
	}
}

func mountPlanPotRoutes(r chi.Router, bank planPots) {
	type splitBody struct {
		GroupID string              `json:"group_id"`
		DueAt   *time.Time          `json:"due_at"`
		Split   string              `json:"split"`
		Items   map[string][]string `json:"items"`
		Amounts map[string]int64    `json:"amounts"`
	}
	decode := func(w http.ResponseWriter, req *http.Request) (splitBody, bool) {
		var in splitBody
		dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 16<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"group_id", "due_at", "split": "equal"|"by_item"|"custom", "items", "amounts"}`)
			return in, false
		}
		return in, true
	}
	r.Post("/v1/workspaces/{wsID}/plans/{planID}/pot", planOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		in, ok := decode(w, req)
		if !ok {
			return
		}
		group, err := passkey.Decode64(in.GroupID)
		if err != nil || len(group) == 0 {
			writeJSONErr(w, http.StatusBadRequest, `the group_id is the group's id, base64url`)
			return
		}
		by := ""
		if actx := auth.GetAuthContext(req.Context()); actx != nil {
			by = actx.UserID
		}
		wsID, planID := chi.URLParam(req, "wsID"), chi.URLParam(req, "planID")
		pot, err := bank.OpenPlanPot(req.Context(), wsID, planID, by, group, in.DueAt, economy.PlanPotSplit{Split: in.Split, Items: in.Items, Amounts: in.Amounts})
		if err != nil {
			writePlanPotErr(w, err)
			return
		}
		slog.Info("plans: pot opened", "workspace_id", wsID, "plan_id", planID, "shares", len(pot.Shares))
		writeJSONOK(w, http.StatusCreated, pot)
	}))
	r.Get("/v1/workspaces/{wsID}/plans/{planID}/pot", planOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		pot, err := bank.PlanPotOf(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "planID"))
		if err != nil {
			writePlanPotErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, pot)
	}))
	r.Put("/v1/workspaces/{wsID}/plans/{planID}/pot/split", planOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		in, ok := decode(w, req)
		if !ok {
			return
		}
		pot, err := bank.SetPlanPotSplit(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "planID"),
			economy.PlanPotSplit{Split: in.Split, Items: in.Items, Amounts: in.Amounts})
		if err != nil {
			writePlanPotErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, pot)
	}))
	r.Post("/v1/workspaces/{wsID}/plans/{planID}/pot/cancel", planOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		wsID, planID := chi.URLParam(req, "wsID"), chi.URLParam(req, "planID")
		pot, err := bank.CancelPlanPot(req.Context(), wsID, planID)
		if err != nil {
			writePlanPotErr(w, err)
			return
		}
		slog.Info("plans: cancelled and its pot given back", "workspace_id", wsID, "plan_id", planID, "shares", len(pot.Shares))
		writeJSONOK(w, http.StatusOK, pot)
	}))

	group := func(w http.ResponseWriter, req *http.Request) ([]byte, bool) {
		g, err := passkey.Decode64(chi.URLParam(req, "groupID"))
		if err != nil || len(g) == 0 {
			writeJSONErr(w, http.StatusBadRequest, "the group id base64url")
			return nil, false
		}
		return g, true
	}
	r.Get("/v1/chat/groups/{groupID}/plans/{planID}/pot", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		g, ok := group(w, req)
		if !ok {
			return
		}
		pot, err := bank.GroupPlanPot(req.Context(), user, g, chi.URLParam(req, "planID"))
		if err != nil {
			writePlanPotErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, pot)
	}))
	type payBody struct {
		economy.PlanSharePayment
		Assertion *passkey.Assertion `json:"assertion"`
	}
	money := r.With(moneyBody) // B50.65: a money route's body is small
	payment := func(w http.ResponseWriter, req *http.Request) (payBody, []byte, bool) {
		var in payBody
		g, ok := group(w, req)
		if !ok {
			return in, nil, false
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"account_id", "amount_minor", "currency", "assertion"}`)
			return in, nil, false
		}
		return in, g, true
	}
	money.Post("/v1/chat/groups/{groupID}/plans/{planID}/pot/challenge", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		in, g, ok := payment(w, req)
		if !ok {
			return
		}
		planID := chi.URLParam(req, "planID")
		c, creds, share, err := bank.PlanShareChallenge(req.Context(), ws, user, g, planID, in.PlanSharePayment)
		if err != nil {
			writePlanPotErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"challenge": c, "allow_credentials": creds, "user_verification": "required",
			"plan_id": planID, "share": share})
	}))
	money.Post("/v1/chat/groups/{groupID}/plans/{planID}/pot/pay", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		in, g, ok := payment(w, req)
		if !ok {
			return
		}
		share, replayed, err := bank.PayPlanShare(req.Context(), ws, user, g, chi.URLParam(req, "planID"), in.PlanSharePayment, in.Assertion)
		if err != nil {
			writePlanPotErr(w, err)
			return
		}
		code := http.StatusCreated
		if replayed {
			code = http.StatusOK
		}
		slog.Info("plans: a share held", "replayed", replayed)
		writeJSONOK(w, code, map[string]any{"share": share, "replayed": replayed})
	}))
}
