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

// agent_connect_handler.go — B68.60: CONNECT AN AGENT BY SCANNING ITS CODE (economy/agent_connect.go).
//
// The owner's phone posts the scanned code to …/agent-connects/read and is shown exactly what the agent is and asks
// for, with the challenge to sign; it posts the code again with the assertion to …/agent-connects, which creates the
// agent and answers it, to open its card. The agent's builder takes its key once at /agent-connects/{requestID}/key,
// signed with the key that signed the code: the key is minted there and never passes through the phone or a chat.

type agentConnectBank interface {
	ReadAgentConnect(ctx context.Context, workspaceID, code string) (economy.AgentConnectView, error)
	ConnectAgent(ctx context.Context, workspaceID, ownerUserID, code string, a *passkey.Assertion) (economy.AgentConnected, error)
	TakeAgentConnectKey(ctx context.Context, request, at, signature string) (workspaceID, account, agentID, name string, err error)
}

func writeAgentConnectErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrAgentConnectInvalid), errors.Is(err, economy.ErrAgentConnectAsks),
		errors.Is(err, economy.ErrWalletKind), errors.Is(err, economy.ErrAgentRule):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, economy.ErrAgentConnectUnsigned), errors.Is(err, passkey.ErrInvalid),
		errors.Is(err, economy.ErrKeyBeforeLivePayment):
		writeJSONErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, economy.ErrAgentConnectWaiting):
		writeJSONOK(w, http.StatusNotFound, map[string]string{"status": "waiting", "error": err.Error()})
	case errors.Is(err, economy.ErrAgentConnectNoKey):
		writeJSONErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, economy.ErrAgentConnectExpired), errors.Is(err, economy.ErrAgentConnectUsed),
		errors.Is(err, economy.ErrAgentConnectKeyGone):
		writeJSONErr(w, http.StatusGone, err.Error())
	case writeMoneyKindRefusal(w, err), writePlanRefusal(w, err):
	default:
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
	}
}

// mountAgentConnectOwnerRoutes is the owner, signed in on their phone, reading a scanned agent's code and connecting it.
// Connecting gives the agent a key through its builder, so it takes keyOwnerOnly, as minting a key directly does.
func mountAgentConnectOwnerRoutes(r chi.Router, bank agentConnectBank) {
	own := func(next func(w http.ResponseWriter, req *http.Request, ws, user string)) http.HandlerFunc {
		return keyOwnerOnly(func(w http.ResponseWriter, req *http.Request) {
			ws := chi.URLParam(req, "wsID")
			actx := auth.GetAuthContext(req.Context())
			if actx == nil || actx.WorkspaceID != ws {
				writeJSONErr(w, http.StatusNotFound, "no such workspace")
				return
			}
			next(w, req, ws, actx.UserID)
		})
	}
	r.Post("/v1/workspaces/{wsID}/agent-connects/read", own(func(w http.ResponseWriter, req *http.Request, ws, _ string) {
		var in struct {
			Code string `json:"code"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 16<<10)).Decode(&in); err != nil || in.Code == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"code": "<the agent's code, as scanned>"}`)
			return
		}
		v, err := bank.ReadAgentConnect(req.Context(), ws, in.Code)
		if err != nil {
			writeAgentConnectErr(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSONOK(w, http.StatusOK, v)
	}))
	r.Post("/v1/workspaces/{wsID}/agent-connects", own(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		var in struct {
			Code      string             `json:"code"`
			Assertion *passkey.Assertion `json:"assertion"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 32<<10)).Decode(&in); err != nil || in.Code == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"code": "<the agent's code>", "assertion": <your passkey's or phone's over the read's challenge>}`)
			return
		}
		out, err := bank.ConnectAgent(req.Context(), ws, user, in.Code, in.Assertion)
		if err != nil {
			slog.Info("agent connect: refused", "workspace_id", ws, "error", err)
			writeAgentConnectErr(w, err)
			return
		}
		slog.Info("agent connect: connected", "workspace_id", ws, "agent_id", out.Agent.ID, "request", out.Request)
		writeJSONOK(w, http.StatusCreated, out)
	}))
}

// mountAgentConnectPublicRoutes is the builder taking its connected agent's key, once, signed with its own key.
func mountAgentConnectPublicRoutes(r chi.Router, bank agentConnectBank, agents agentBank, keys agentKeyIssuer) {
	r.Post("/agent-connects/{requestID}/key", func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			At        string `json:"at"`
			Signature string `json:"signature"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<10)).Decode(&in); err != nil || in.At == "" || in.Signature == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"at": "<now, RFC 3339>", "signature": "<base64url Ed25519 over talyvor-agent-key-v1:<request>:<at>>"}`)
			return
		}
		request := chi.URLParam(req, "requestID")
		ws, account, agentID, name, err := bank.TakeAgentConnectKey(req.Context(), request, in.At, in.Signature)
		if err != nil {
			writeAgentConnectErr(w, err)
			return
		}
		raw, key, status, err := mintAgentKey(req.Context(), agents, keys, ws, agentID, name+" (connected)")
		if err != nil {
			writeJSONErr(w, status, err.Error())
			return
		}
		slog.Info("agent connect: key taken by its builder", "workspace_id", ws, "agent_id", agentID, "key_id", key.ID)
		w.Header().Set("Cache-Control", "no-store")
		// Whose account it joined, for the builder to check before using the key: whoever scans a code first connects it.
		writeJSONOK(w, http.StatusOK, map[string]string{"agent_id": agentID, "key": raw, "connected_to": account})
	})
}
