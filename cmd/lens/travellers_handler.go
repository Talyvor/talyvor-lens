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

// B69.7 — traveller details, locked and sent only to the service at booking (internal/economy/travellers.go):
//
//	GET    /v1/workspaces/{wsID}/travellers                {"travellers": [...]}: each one masked, the first name,
//	                                                       "Passport on file, ends 42" and every detail "On file"
//	POST   /v1/workspaces/{wsID}/travellers                {"given_names", "surname", "date_of_birth", "nationality",
//	                                                       "passport_number", "passport_expiry", "loyalty": [{"programme",
//	                                                       "number"}]}: kept sealed, answered masked (201)
//	DELETE /v1/workspaces/{wsID}/travellers/{travellerID}  delete them and their details (204)
//	GET    /v1/workspaces/{wsID}/traveller-sends           {"sends": [...]}: "Who received them", the service, the plan,
//	                                                       when, the latest first
//
// Only the workspace's owner, signed in, or the operator: no key, an agent's own included, reaches a traveller (403),
// and another workspace's answers 404. Nothing a traveller holds is logged, put in a URL or echoed in an error: a
// refused body is answered with the field that is wrong, never what was in it. Logs ids only.

type travellerBank interface {
	AddTraveller(ctx context.Context, workspaceID string, in economy.TravellerInput) (economy.Traveller, error)
	Travellers(ctx context.Context, workspaceID string) ([]economy.Traveller, error)
	DeleteTraveller(ctx context.Context, workspaceID, id string) error
	TravellerSends(ctx context.Context, workspaceID string) ([]economy.TravellerSend, error)
}

// travellerOwnerOnly admits the workspace owner's signed-in session (a token carrying auth.ScopeKeys, which no key can
// be given) or the operator, and refuses every key 403.
func travellerOwnerOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		actx := auth.GetAuthContext(req.Context())
		if actx == nil || actx.AuthMethod == auth.MethodWorkspaceKey || actx.AuthMethod == auth.MethodSessionKey ||
			!actx.HasScope(auth.ScopeKeys) {
			writeJSONErr(w, http.StatusForbidden, "only the workspace's owner, signed in, keeps its travellers")
			return
		}
		next(w, req)
	}
}

func writeTravellerErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrTravellerNotFound):
		writeJSONErr(w, http.StatusNotFound, "traveller not found")
	case errors.Is(err, economy.ErrTraveller):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, economy.ErrTravellerNoCustody):
		writeJSONErr(w, http.StatusServiceUnavailable, "traveller details cannot be kept here yet")
	default:
		writeJSONErr(w, http.StatusInternalServerError, "the travellers could not be read or kept")
	}
}

func mountTravellerRoutes(r chi.Router, bank travellerBank) {
	r.Get("/v1/workspaces/{wsID}/travellers", travellerOwnerOnly(func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.Travellers(req.Context(), chi.URLParam(req, "wsID"))
		if err != nil {
			writeTravellerErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"travellers": out})
	}))
	r.Post("/v1/workspaces/{wsID}/travellers", travellerOwnerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in economy.TravellerInput
		dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 8<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			// Never the decoder's own words: they can quote what was sent.
			writeJSONErr(w, http.StatusBadRequest, `body must be {"given_names", "surname", "date_of_birth", "nationality", `+
				`"passport_number", "passport_expiry", "loyalty": [{"programme", "number"}]}, every value text`)
			return
		}
		wsID := chi.URLParam(req, "wsID")
		out, err := bank.AddTraveller(req.Context(), wsID, in)
		if err != nil {
			writeTravellerErr(w, err)
			return
		}
		slog.Info("travellers: kept", "workspace_id", wsID, "traveller_id", out.ID)
		writeJSONOK(w, http.StatusCreated, out)
	}))
	r.Delete("/v1/workspaces/{wsID}/travellers/{travellerID}", travellerOwnerOnly(func(w http.ResponseWriter, req *http.Request) {
		wsID, id := chi.URLParam(req, "wsID"), chi.URLParam(req, "travellerID")
		if err := bank.DeleteTraveller(req.Context(), wsID, id); err != nil {
			writeTravellerErr(w, err)
			return
		}
		slog.Info("travellers: deleted", "workspace_id", wsID, "traveller_id", id)
		w.WriteHeader(http.StatusNoContent)
	}))
	r.Get("/v1/workspaces/{wsID}/traveller-sends", travellerOwnerOnly(func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.TravellerSends(req.Context(), chi.URLParam(req, "wsID"))
		if err != nil {
			writeTravellerErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"sends": out})
	}))
}
