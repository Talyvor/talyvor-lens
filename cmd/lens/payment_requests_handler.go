package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/storedanswers"
)

// B40.3 — prepare, never pay: payment requests an assistant or an agent prepares for the person to approve
// (economy/payment_requests.go). Nothing here moves money.
//
//	POST /v1/money/payment-requests            Idempotency-Key: <key>   {"client", "items": [{"payee_id", "currency",
//	                                           "amount_minor", "reference"} | {"listing_id", "reference"}]} — the request
//	                                           with each item auto, needs_approval or blocked, its frozen payload and
//	                                           hash, and the approval links (201; the same key and body again: 200, the
//	                                           same request; the same key with another body: 409)
//	GET  /v1/money/payment-requests?status=pending_approval — {"requests": […]} waiting for approval, newest first (B40.38)
//	GET  /v1/money/payment-requests?status=decided — {"requests": […]} approved, cancelled or expired, each with its
//	                                           decided_at and its decision in words ("Approved and paid", "Approved",
//	                                           "Declined", "Expired"), newest decision first, at most 20 (B57.148, B57.161)
//	GET  /v1/money/payment-requests/{id}       — its status
//	POST /v1/money/payment-requests/{id}/cancel — cancelled
//
// B40.5 — one approval for the whole batch, then each item paid once (economy/payment_approvals.go):
//
//	POST /v1/money/payment-requests/{id}/approval {"positions": [1, 3]} — the statement to sign approving those items
//	                                           (every item needing approval when none is named), its challenge and the
//	                                           passkeys that may sign it; the owner's or an admin's
//	POST /v1/money/payment-requests/{id}/approve {"statement", "assertion"} — keeps the signed approval and pays each
//	                                           approved item and each auto item; again: 409, nothing paid twice
//	POST /v1/money/payment-requests/{id}/pay   — pays the auto items under their mandates (and an approved request's
//	                                           items not yet paid); the preparer's
//	GET  /v1/money/payment-requests/{id}/record — the request's hash-chained record, and whether it verifies
//
// B41.114 — limits per assistant (economy/assistant_limits.go): a request that would take its client over its daily
// limit is refused, 403, and nothing is kept.
//
//	GET  /v1/money/assistant-limits            — {"limits": [{"client", "currency", "per_day_minor", "prepared_today_minor",
//	                                           "updated_by", "updated_at"}]}; the owner's or an admin's
//	PUT  /v1/money/assistant-limits            {"client", "currency", "per_day_minor", "assertion"} — sets that client's
//	                                           daily limit; 0 removes it; the owner's or an admin's. A raise or a removal
//	                                           carries the assertion over …/challenge (B41.209); a first or lower limit none
//	POST /v1/money/assistant-limits/challenge  {"client", "currency", "per_day_minor"} — {"looser", "was_minor"} and, when
//	                                           looser, the challenge that change is signed over and the passkeys that may
//	                                           sign it; removing a limit there is not: 404
//
// The owner or an admin names the client ("chat", "voice", "mcp:<client id>"; their own key's by default); an agent's
// key is always judged as itself, "key:<its id>", and sees only its own requests. Mounted in the authed group.

type paymentRequestBank interface {
	AgentOfKey(ctx context.Context, scopedKeyID string) (agentID, workspaceID string, err error)
	PreparePaymentRequest(ctx context.Context, workspaceID, by, idempotencyKey string, in economy.PaymentRequestIn) (economy.PaymentRequest, bool, error)
	PaymentRequest(ctx context.Context, workspaceID, agentID, id string) (economy.PaymentRequest, error)
	PendingPaymentRequests(ctx context.Context, workspaceID, agentID string) ([]economy.PaymentRequest, error)
	DecidedPaymentRequests(ctx context.Context, workspaceID, agentID string) ([]economy.PaymentRequest, error)
	CancelPaymentRequest(ctx context.Context, workspaceID, agentID, id, by string) (economy.PaymentRequest, error)
	PrepareRequestApproval(ctx context.Context, workspaceID, id string, positions []int, reason string) (statement, challenge string, credentialIDs []string, err error)
	ApprovePaymentRequest(ctx context.Context, workspaceID, id, by, statement string, a *passkey.Assertion) (economy.PaymentRequest, error)
	PayPaymentRequest(ctx context.Context, workspaceID, agentID, id string) (economy.PaymentRequest, error)
	AuditRecord(ctx context.Context, workspaceID, subject string) ([]economy.AuditEntry, error)
	AssistantLimits(ctx context.Context, workspaceID string) ([]economy.AssistantLimit, error)
	SetAssistantLimit(ctx context.Context, workspaceID, by, client, currency string, perDayMinor int64, a *passkey.Assertion) error
	AssistantLimitChallenge(ctx context.Context, workspaceID, client, currency string, perDayMinor int64) (looser bool, was int64, challenge string, credentialIDs []string, err error)
}

func mountPaymentRequestRoutes(r chi.Router, bank paymentRequestBank) {
	r = r.With(moneyBody) // B50.65: a money route's body is small
	caller := func(w http.ResponseWriter, req *http.Request, roles ...string) (ws, agentID, keyID, by string, ok bool) {
		ws, _ = auth.WorkspaceIdentity(req.Context())
		if actx := auth.GetAuthContext(req.Context()); actx != nil {
			keyID = actx.APIKeyID
		}
		if ws == "" {
			writeJSONErr(w, http.StatusBadRequest, "payment requests are a workspace's: use a workspace's key")
			return "", "", "", "", false
		}
		if who, owner := storedanswers.OwnerOrRole(req.Context(), roles...); owner {
			return ws, "", keyID, who, true
		}
		if keyID != "" {
			agentID, _, _ = bank.AgentOfKey(req.Context(), keyID)
		}
		if agentID == "" {
			writeJSONErr(w, http.StatusForbidden, "only the workspace's owner, an admin or an agent's own key may prepare payment requests")
			return "", "", "", "", false
		}
		return ws, agentID, keyID, "agent:" + agentID, true
	}
	refuse := func(w http.ResponseWriter, err error) bool {
		switch {
		case errors.Is(err, economy.ErrAssistantLimit), errors.Is(err, economy.ErrAssistantLimitUnsigned), errors.Is(err, economy.ErrKeyBeforeLivePayment):
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case errors.Is(err, economy.ErrPaymentRequest):
			writeJSONErr(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, passkey.ErrInvalid):
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case errors.Is(err, economy.ErrPaymentRequestConflict), errors.Is(err, economy.ErrPaymentRequestApproved):
			writeJSONErr(w, http.StatusConflict, err.Error())
		case errors.Is(err, economy.ErrPaymentRequestNotFound), errors.Is(err, economy.ErrAssistantLimitNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			return false
		}
		return true
	}
	r.Post("/v1/money/payment-requests", func(w http.ResponseWriter, req *http.Request) {
		ws, agentID, keyID, by, ok := caller(w, req, moneyRoles...)
		if !ok {
			return
		}
		raw, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
		if err != nil {
			writeJSONErr(w, http.StatusBadRequest, "the body could not be read")
			return
		}
		if refuse(w, economy.RefuseAssistantPayeeDetails(raw)) {
			return
		}
		var in economy.PaymentRequestIn
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"client", "items": [{"payee_id", "currency", "amount_minor", "reference"} | {"listing_id", "reference"}]}`)
			return
		}
		if in.Client, err = economy.PaymentRequestClient(keyID, agentID, in.Client); refuse(w, err) {
			return
		}
		in.AgentID = agentID
		pr, again, err := bank.PreparePaymentRequest(req.Context(), ws, by, req.Header.Get("Idempotency-Key"), in)
		if refuse(w, err) {
			return
		}
		code := http.StatusCreated
		if again {
			code = http.StatusOK
		}
		writeJSONOK(w, code, pr)
	})
	r.Get("/v1/money/payment-requests", func(w http.ResponseWriter, req *http.Request) {
		ws, agentID, _, _, ok := caller(w, req)
		if !ok {
			return
		}
		list := bank.PendingPaymentRequests
		switch req.URL.Query().Get("status") {
		case "pending_approval":
		case "decided":
			list = bank.DecidedPaymentRequests
		default:
			writeJSONErr(w, http.StatusBadRequest, "list with ?status=pending_approval or ?status=decided")
			return
		}
		prs, err := list(req.Context(), ws, agentID)
		if refuse(w, err) {
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"requests": prs})
	})
	r.Get("/v1/money/payment-requests/{id}", func(w http.ResponseWriter, req *http.Request) {
		ws, agentID, _, _, ok := caller(w, req)
		if !ok {
			return
		}
		pr, err := bank.PaymentRequest(req.Context(), ws, agentID, chi.URLParam(req, "id"))
		if refuse(w, err) {
			return
		}
		writeJSONOK(w, http.StatusOK, pr)
	})
	r.Post("/v1/money/payment-requests/{id}/cancel", func(w http.ResponseWriter, req *http.Request) {
		ws, agentID, _, by, ok := caller(w, req, moneyRoles...)
		if !ok {
			return
		}
		pr, err := bank.CancelPaymentRequest(req.Context(), ws, agentID, chi.URLParam(req, "id"), by)
		if refuse(w, err) {
			return
		}
		writeJSONOK(w, http.StatusOK, pr)
	})
	ownerOnly := func(w http.ResponseWriter, req *http.Request, roles ...string) (ws, by string, ok bool) {
		ws, agentID, _, by, ok := caller(w, req, roles...)
		if ok && agentID != "" {
			writeJSONErr(w, http.StatusForbidden, "only the workspace's owner or an admin approves a payment request")
			return "", "", false
		}
		return ws, by, ok
	}
	r.Get("/v1/money/assistant-limits", func(w http.ResponseWriter, req *http.Request) {
		ws, _, ok := ownerOnly(w, req)
		if !ok {
			return
		}
		limits, err := bank.AssistantLimits(req.Context(), ws)
		if refuse(w, err) {
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"limits": limits})
	})
	type limitChange struct {
		Client      string             `json:"client"`
		Currency    string             `json:"currency"`
		PerDayMinor int64              `json:"per_day_minor"`
		Assertion   *passkey.Assertion `json:"assertion"`
	}
	const limitBody = `body must be {"client": "mcp:<client id>", "currency": "GBP", "per_day_minor": 20000}, with "assertion" for a raise or a removal`
	r.Put("/v1/money/assistant-limits", func(w http.ResponseWriter, req *http.Request) {
		ws, by, ok := ownerOnly(w, req)
		if !ok {
			return
		}
		var in limitChange
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, limitBody)
			return
		}
		if refuse(w, bank.SetAssistantLimit(req.Context(), ws, by, in.Client, in.Currency, in.PerDayMinor, in.Assertion)) {
			return
		}
		limits, err := bank.AssistantLimits(req.Context(), ws)
		if refuse(w, err) {
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"limits": limits})
	})
	r.Post("/v1/money/assistant-limits/challenge", func(w http.ResponseWriter, req *http.Request) {
		ws, _, ok := ownerOnly(w, req)
		if !ok {
			return
		}
		var in limitChange
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil || in.Assertion != nil {
			writeJSONErr(w, http.StatusBadRequest, limitBody)
			return
		}
		looser, was, challenge, creds, err := bank.AssistantLimitChallenge(req.Context(), ws, in.Client, in.Currency, in.PerDayMinor)
		if refuse(w, err) {
			return
		}
		out := map[string]any{"looser": looser, "was_minor": was}
		if looser {
			out["challenge"], out["allow_credentials"], out["user_verification"] = challenge, creds, "required"
		}
		writeJSONOK(w, http.StatusOK, out)
	})
	r.Post("/v1/money/payment-requests/{id}/approval", func(w http.ResponseWriter, req *http.Request) {
		ws, _, ok := ownerOnly(w, req, approvalRoles...)
		if !ok {
			return
		}
		var in struct {
			Positions []int  `json:"positions"`
			Reason    string `json:"reason"` // B41.103: why items flagged a duplicate or a changed bank detail are approved
		}
		if req.ContentLength != 0 && json.NewDecoder(req.Body).Decode(&in) != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"positions": [1, 2], "reason": "…"}, or empty for every item that needs approval`)
			return
		}
		statement, challenge, creds, err := bank.PrepareRequestApproval(req.Context(), ws, chi.URLParam(req, "id"), in.Positions, in.Reason)
		if refuse(w, err) {
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"statement": statement, "challenge": challenge, "allow_credentials": creds,
			"user_verification": "required"})
	})
	r.Post("/v1/money/payment-requests/{id}/approve", func(w http.ResponseWriter, req *http.Request) {
		ws, by, ok := ownerOnly(w, req, approvalRoles...)
		if !ok {
			return
		}
		var in struct {
			Statement string             `json:"statement"`
			Assertion *passkey.Assertion `json:"assertion"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil || in.Statement == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"statement": "<the JSON /approval returned>", "assertion": {credential_id, client_data_json, authenticator_data, signature} or {device_id, signature}}`)
			return
		}
		pr, err := bank.ApprovePaymentRequest(req.Context(), ws, chi.URLParam(req, "id"), by, in.Statement, in.Assertion)
		if refuse(w, err) {
			return
		}
		writeJSONOK(w, http.StatusOK, pr)
	})
	r.Post("/v1/money/payment-requests/{id}/pay", func(w http.ResponseWriter, req *http.Request) {
		ws, agentID, _, _, ok := caller(w, req, moneyRoles...)
		if !ok {
			return
		}
		pr, err := bank.PayPaymentRequest(req.Context(), ws, agentID, chi.URLParam(req, "id"))
		if refuse(w, err) {
			return
		}
		writeJSONOK(w, http.StatusOK, pr)
	})
	r.Get("/v1/money/payment-requests/{id}/record", func(w http.ResponseWriter, req *http.Request) {
		ws, agentID, _, _, ok := caller(w, req)
		if !ok {
			return
		}
		id := chi.URLParam(req, "id")
		if _, err := bank.PaymentRequest(req.Context(), ws, agentID, id); refuse(w, err) {
			return
		}
		entries, err := bank.AuditRecord(req.Context(), ws, id)
		if refuse(w, err) {
			return
		}
		verified, broken := true, ""
		if err := economy.VerifyAuditChain(entries); err != nil {
			verified, broken = false, err.Error()
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"request_id": id, "entries": entries, "verified": verified, "broken": broken})
	})
}
