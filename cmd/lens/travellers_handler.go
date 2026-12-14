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
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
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
// B69.48 — shown to the owner once a passkey signs (screen 20's "Show with your passkey", the phone's "Show with Face ID"):
//
//	POST /v1/workspaces/{wsID}/travellers/{travellerID}/show/challenge  {"challenge", "allow_credentials",
//	                                                                   "user_verification"}: a challenge naming that
//	                                                                   traveller; 409 when the workspace has no key
//	POST /v1/workspaces/{wsID}/travellers/{travellerID}/show            {"assertion": {...}}: that traveller's details,
//	                                                                   once, no-store; 403 unsigned, signed for another
//	                                                                   traveller, or replayed
//
// Only the workspace's owner, signed in, or the operator: no key, an agent's own included, reaches a traveller (403),
// and another workspace's answers 404. Nothing a traveller holds is logged, put in a URL or echoed in an error: a
// refused body is answered with the field that is wrong, never what was in it. Logs ids only.

type travellerBank interface {
	AddTraveller(ctx context.Context, workspaceID string, in economy.TravellerInput) (economy.Traveller, error)
	Travellers(ctx context.Context, workspaceID string) ([]economy.Traveller, error)
	DeleteTraveller(ctx context.Context, workspaceID, id string) error
	TravellerSends(ctx context.Context, workspaceID string) ([]economy.TravellerSend, error)
	TravellerShowChallenge(ctx context.Context, workspaceID, id string) (challenge string, credentialIDs []string, err error)
	ShowTraveller(ctx context.Context, workspaceID, id string, a *passkey.Assertion) (partners.TravellerDetails, error)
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
	case errors.Is(err, economy.ErrTravellerShowNoKey):
		writeJSONErr(w, http.StatusConflict, "add a passkey, or turn on Face ID on the phone, to see a traveller's details")
	case errors.Is(err, economy.ErrTravellerShowUnsigned), errors.Is(err, passkey.ErrInvalid):
		writeJSONErr(w, http.StatusForbidden, "a traveller's details are shown only once your passkey or the phone's Face ID signs for that traveller")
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
	r.Post("/v1/workspaces/{wsID}/travellers/{travellerID}/show/challenge", travellerOwnerOnly(func(w http.ResponseWriter, req *http.Request) {
		c, creds, err := bank.TravellerShowChallenge(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "travellerID"))
		if err != nil {
			writeTravellerErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"challenge": c, "allow_credentials": creds, "user_verification": "required"})
	}))
	r.Post("/v1/workspaces/{wsID}/travellers/{travellerID}/show", travellerOwnerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Assertion *passkey.Assertion `json:"assertion"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 64<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"assertion": {...}}, signed over this traveller's show challenge`)
			return
		}
		wsID, id := chi.URLParam(req, "wsID"), chi.URLParam(req, "travellerID")
		d, err := bank.ShowTraveller(req.Context(), wsID, id, in.Assertion)
		if err != nil {
			writeTravellerErr(w, err)
			return
		}
		slog.Info("travellers: shown to the owner", "workspace_id", wsID, "traveller_id", id)
		w.Header().Set("Cache-Control", "no-store")
		writeJSONOK(w, http.StatusOK, map[string]any{"traveller_id": id, "details": d})
	}))
}
