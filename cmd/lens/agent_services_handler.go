package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/storedanswers"
)

// B69.1 — services an agent can hold (internal/economy/agent_services.go):
//
//	GET    /v1/workspaces/{wsID}/services                                  Lens's list of services, with whether this
//	                                                                        workspace asked to be told when each opens
//	POST   /v1/workspaces/{wsID}/services/{serviceID}/tell-me-when         "Tell me when" a service with no door opens
//	GET    /v1/workspaces/{wsID}/agents/{agentID}/services                 the agent's connections in force
//	POST   /v1/workspaces/{wsID}/agents/{agentID}/services/{serviceID}/challenge
//	                                                                        {"abilities", "limit_minor", "currency"}:
//	                                                                        whether it widens, and the challenge it is
//	                                                                        signed over
//	PUT    /v1/workspaces/{wsID}/agents/{agentID}/services/{serviceID}     the same and, when it widens, "assertion":
//	                                                                        connect, widen or narrow
//	DELETE /v1/workspaces/{wsID}/agents/{agentID}/services/{serviceID}     disconnect, at once
//	POST   /v1/workspaces/{wsID}/services/{serviceID}/search               B69.2: search the service, with a
//	                                                                        partners.ServiceQuery: the owner any open
//	                                                                        one, an agent's own key only one it holds
//	                                                                        search at (403 otherwise), anyone else 403
//
// Anyone of the workspace reads, as the agent book's reads: the owner, every role and its keys. An agent's own key reads
// the list and its own agent's services only (another agent's 403), and connects nothing: only the owner connects and
// disconnects, in the sheet. An agent of another
// workspace answers 404. Logs counts only.

type agentServices interface {
	keyAgents
	ServiceCatalogue(ctx context.Context, workspaceID string) ([]economy.ServiceProvider, error)
	AgentServices(ctx context.Context, workspaceID, agentID string) ([]economy.AgentService, error)
	ServiceGrantChallenge(ctx context.Context, workspaceID, agentID, providerID string, g economy.ServiceGrant) (widens bool, challenge string, credentialIDs []string, err error)
	GrantAgentService(ctx context.Context, workspaceID, agentID, providerID string, g economy.ServiceGrant, a *passkey.Assertion) (economy.AgentService, error)
	RevokeAgentService(ctx context.Context, workspaceID, agentID, providerID string) error
	TellMeWhen(ctx context.Context, workspaceID, providerID string) (economy.ServiceProvider, error)
	SearchService(ctx context.Context, workspaceID, agentID, providerID string, q partners.ServiceQuery) (economy.ServiceSearchResult, error)
}

// serviceOwnerSide admits the owner to a route that changes an agent's services, and refuses an agent's own key 403.
func serviceOwnerSide(bank agentServices, next http.HandlerFunc) http.HandlerFunc {
	return ownerOnly(func(w http.ResponseWriter, req *http.Request) {
		own, err := keyAgent(req, bank)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if own != "" {
			writeJSONErr(w, http.StatusForbidden, "only the agent's owner connects a service; an agent can show one with service_suggest_connect")
			return
		}
		next(w, req)
	})
}

func writeServiceErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrAgentNotFound), errors.Is(err, economy.ErrServiceNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrServiceGrant), errors.Is(err, economy.ErrServiceQuery):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, economy.ErrServiceNotYet):
		writeJSONErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, economy.ErrPasskeyRequired), errors.Is(err, passkey.ErrInvalid), errors.Is(err, economy.ErrLockedDown),
		errors.Is(err, economy.ErrServiceNotGranted), errors.Is(err, economy.ErrKeyBeforeLivePayment): // B71.1
		writeJSONErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, partners.ErrServiceUnavailable):
		writeJSONErr(w, http.StatusBadGateway, err.Error())
	default:
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
	}
}

func mountAgentServiceRoutes(r chi.Router, bank agentServices) {
	r.Get("/v1/workspaces/{wsID}/services", func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.ServiceCatalogue(req.Context(), chi.URLParam(req, "wsID"))
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"services": out})
	})
	r.Post("/v1/workspaces/{wsID}/services/{serviceID}/tell-me-when", serviceOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.TellMeWhen(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "serviceID"))
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, out)
	}))
	r.Post("/v1/workspaces/{wsID}/services/{serviceID}/search", func(w http.ResponseWriter, req *http.Request) {
		own, err := keyAgent(req, bank)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if _, owner := storedanswers.OwnerOrAdmin(req.Context()); own == "" && !owner {
			writeJSONErr(w, http.StatusForbidden, "only the workspace's owner searches as the owner; an agent searches with its own key")
			return
		}
		var q partners.ServiceQuery
		dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 16<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&q); err != nil && !errors.Is(err, io.EOF) {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"kind", "what", "where", "origin", "from_date", "to_date", "people", "currency"}, each optional`)
			return
		}
		wsID, serviceID := chi.URLParam(req, "wsID"), chi.URLParam(req, "serviceID")
		out, err := bank.SearchService(req.Context(), wsID, own, serviceID, q)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		slog.Info("services: searched", "workspace_id", wsID, "agent_id", own, "service", serviceID, "options", len(out.Options))
		writeJSONOK(w, http.StatusOK, out)
	})
	r.Get("/v1/workspaces/{wsID}/agents/{agentID}/services", func(w http.ResponseWriter, req *http.Request) {
		agentID := chi.URLParam(req, "agentID")
		own, err := keyAgent(req, bank)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if own != "" && own != agentID {
			writeJSONErr(w, http.StatusForbidden, "an agent's key reads only its own services")
			return
		}
		out, err := bank.AgentServices(req.Context(), chi.URLParam(req, "wsID"), agentID)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"agent_id": agentID, "services": out})
	})
	readGrant := func(w http.ResponseWriter, req *http.Request) (economy.ServiceGrant, *passkey.Assertion, bool) {
		var in struct {
			economy.ServiceGrant
			Assertion *passkey.Assertion `json:"assertion"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 64<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"abilities": ["search"], "limit_minor": <the most for one booking>, "currency": "GBP"|"EUR"|"USD"}`)
			return in.ServiceGrant, nil, false
		}
		return in.ServiceGrant, in.Assertion, true
	}
	r.Post("/v1/workspaces/{wsID}/agents/{agentID}/services/{serviceID}/challenge", serviceOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		g, _, ok := readGrant(w, req)
		if !ok {
			return
		}
		widens, c, creds, err := bank.ServiceGrantChallenge(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), chi.URLParam(req, "serviceID"), g)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"widens": widens, "challenge": c, "allow_credentials": creds, "user_verification": "required"})
	}))
	r.Put("/v1/workspaces/{wsID}/agents/{agentID}/services/{serviceID}", serviceOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		g, a, ok := readGrant(w, req)
		if !ok {
			return
		}
		wsID, agentID := chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID")
		out, err := bank.GrantAgentService(req.Context(), wsID, agentID, chi.URLParam(req, "serviceID"), g, a)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		slog.Info("agent services: connected", "workspace_id", wsID, "agent_id", agentID, "service", out.Service.ID,
			"abilities", len(out.Abilities))
		writeJSONOK(w, http.StatusOK, out)
	}))
	r.Delete("/v1/workspaces/{wsID}/agents/{agentID}/services/{serviceID}", serviceOwnerSide(bank, func(w http.ResponseWriter, req *http.Request) {
		wsID, agentID, serviceID := chi.URLParam(req, "wsID"), chi.URLParam(req, "agentID"), chi.URLParam(req, "serviceID")
		if err := bank.RevokeAgentService(req.Context(), wsID, agentID, serviceID); err != nil {
			writeServiceErr(w, err)
			return
		}
		slog.Info("agent services: disconnected", "workspace_id", wsID, "agent_id", agentID, "service", serviceID)
		w.WriteHeader(http.StatusNoContent)
	}))
}
