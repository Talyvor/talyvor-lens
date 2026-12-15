package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/screening"
	"github.com/talyvor/lens/internal/storedanswers"
)

// B30.17 — send money to people and companies outside Talyvor (economy/money_payments.go).
//
//	POST /v1/money/payments   {payee_id, amount_minor, currency, reference, account_id, funding, idempotency_key}, or the
//	                          key as the Idempotency-Key header — pays a saved payee from the company's account in the
//	                          currency, or account_id; an agent's key pays from its own account, judged by its rules. An
//	                          approval it needs is filed and the payment refused (403) until the owner approves it.
//	                          With quote_id it is an international payment at that quote (B30.22), its fee on top.
//	                          B54.33: the owner's or an admin's payment, once the workspace has a passkey or device key,
//	                          also takes "assertion", that key's signature over the challenge below for exactly this
//	                          payment; without it, or signed for another, it pays nothing (403).
//	                          B28.346: payee_name in place of payee_id pays the one saved payee of that name, in any
//	                          case and spacing, as paying its id does; a name none has is 404, one two share 409. The
//	                          challenge and the quote take payee_name too.
//	POST /v1/money/payments/challenge {the payment, as it will be sent} — B54.33: {challenge, allow_credentials}, the
//	                          challenge it is signed over (a passkey's, or the phone's device key's).
//	POST /v1/money/payments/quote {payee_id, amount_minor, currency, account_id, funding} — B30.22: prices a payment
//	                          to a payee whose account is in another currency: the partner's cost, Talyvor's fee, the
//	                          total that leaves the account, the rate and what arrives, good until expires_at.
//	GET  /v1/money/payments   ?agent_id= — the payments out, newest first
//	GET  /v1/money/payments/{id} — one payment, after asking the partner where it stands now
//	GET  /v1/money/payments/{id}/entry — B30.147: the entry that took a completed payment's money out (its entry_id):
//	                          every posting with its account's purpose (company, agent, hold, partner, revenue),
//	                          amount_minor and currency, and the sums per currency. 409 while it is not posted.
//
// The workspace is the key's. Its owner or an admin pays from and reads any of its accounts; an agent's own key only
// its own. Mounted in the authed group.

type moneyPaymentBank interface {
	AgentOfKey(ctx context.Context, scopedKeyID string) (agentID, workspaceID string, err error)
	PayeeByName(ctx context.Context, workspaceID, name string) (economy.OutsidePayee, error)
	PayOutside(ctx context.Context, workspaceID string, in economy.OutsidePayment) (economy.OutsidePayment, error)
	PayOutsideSigned(ctx context.Context, workspaceID string, in economy.OutsidePayment, a *passkey.Assertion) (economy.OutsidePayment, error)
	PaymentChallenge(ctx context.Context, workspaceID string, in economy.OutsidePayment) (string, []string, error)
	QuoteInternational(ctx context.Context, workspaceID string, in economy.OutsidePayment) (economy.InternationalQuote, error)
	OutsidePayments(ctx context.Context, workspaceID, agentID string) ([]economy.OutsidePayment, error)
	RefreshOutsidePayment(ctx context.Context, workspaceID, agentID, id string) (economy.OutsidePayment, error)
	OutsidePaymentEntry(ctx context.Context, workspaceID, agentID, id string) (economy.PaymentEntry, error)
}

// moneyCaller is the key's workspace and the agent it may act for: "" for the owner or an admin, who may act for any,
// and for a role session holding one of roles (B28.342). agentOf is bank.AgentOfKey. It writes the refusal and
// answers ok false when the key may not make payments.
func moneyCaller(w http.ResponseWriter, req *http.Request, agentOf func(context.Context, string) (string, string, error), roles ...string) (ws, agentID string, ok bool) {
	ws, _ = auth.WorkspaceIdentity(req.Context())
	if ws == "" {
		writeJSONErr(w, http.StatusBadRequest, "payments are a workspace's: use a workspace's key")
		return "", "", false
	}
	if _, owner := storedanswers.OwnerOrRole(req.Context(), roles...); owner {
		return ws, "", true
	}
	if actx := auth.GetAuthContext(req.Context()); actx != nil && actx.APIKeyID != "" {
		agentID, _, _ = agentOf(req.Context(), actx.APIKeyID)
	}
	if agentID == "" {
		writeJSONErr(w, http.StatusForbidden, "only the workspace's owner, an admin or an agent's own key may make payments")
		return "", "", false
	}
	return ws, agentID, true
}

// withChatUser carries to req the person its session names when they are signing in to their own account, as the chat
// routes name them (chatPerson), so a money call may read their chat contacts (B68.78). A role session, a key and
// another account's session carry no one.
func withChatUser(req *http.Request) *http.Request {
	actx := auth.GetAuthContext(req.Context())
	if actx == nil || actx.AuthMethod != auth.MethodJWT || actx.Role != "" || actx.UserID == "" || actx.UserID != actx.WorkspaceID {
		return req
	}
	return req.WithContext(economy.WithChatUser(req.Context(), actx.UserID))
}

func mountMoneyPaymentRoutes(r chi.Router, bank moneyPaymentBank) {
	r = r.With(moneyBody) // B50.65: a money route's body is small
	caller := func(w http.ResponseWriter, req *http.Request, roles ...string) (ws, agentID string, ok bool) {
		return moneyCaller(w, req, bank.AgentOfKey, roles...)
	}
	// payee is in's payee: payee_id, or else the one saved payee called payee_name (B28.346). It writes the refusal and
	// answers ok false when the name finds no one payee.
	payee := func(w http.ResponseWriter, req *http.Request, ws string, in economy.OutsidePayment) (id string, ok bool) {
		if in.PayeeID != "" || strings.TrimSpace(in.PayeeName) == "" {
			return in.PayeeID, true
		}
		p, err := bank.PayeeByName(req.Context(), ws, in.PayeeName)
		if err != nil {
			writePaymentErr(w, err)
			return "", false
		}
		return p.ID, true
	}
	r.With(withTask).Post("/v1/money/payments", func(w http.ResponseWriter, req *http.Request) {
		ws, agentID, ok := caller(w, req, moneyRoles...)
		if !ok {
			return
		}
		var in struct {
			economy.OutsidePayment
			Assertion *passkey.Assertion `json:"assertion"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"payee_id", "amount_minor", "currency", "reference", "idempotency_key"}`)
			return
		}
		if k := req.Header.Get("Idempotency-Key"); k != "" {
			in.IdempotencyKey = k
		}
		if c := in.ScamCheck; c != nil { // B41.201: the owner's own answers, and a yes paid only once confirmed
			switch {
			case agentID != "":
				writeJSONErr(w, http.StatusForbidden, "scam_check is the owner's answers: an agent's own key does not send one")
				return
			case (c.ToldToPayUrgently || c.DetailsByMessage) && !c.ConfirmedAnyway:
				writeJSONErr(w, http.StatusBadRequest, "scam_check: a yes to either question needs confirmed_anyway before the payment is sent")
				return
			}
		}
		payeeID, ok := payee(w, req, ws, in.OutsidePayment)
		if !ok {
			return
		}
		pay := economy.OutsidePayment{AccountID: in.AccountID, AgentID: agentID, PayeeID: payeeID,
			AmountMinor: in.AmountMinor, Currency: in.Currency, Funding: in.Funding, Reference: in.Reference, IdempotencyKey: in.IdempotencyKey,
			QuoteID: in.QuoteID, ScamCheck: in.ScamCheck}
		var p economy.OutsidePayment
		var err error
		if agentID == "" { // a person paying signs it (B54.33); an agent's own key is judged by its rules
			p, err = bank.PayOutsideSigned(req.Context(), ws, pay, in.Assertion)
		} else {
			p, err = bank.PayOutside(req.Context(), ws, pay)
		}
		if err != nil {
			writePaymentErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusCreated, p)
	})
	r.Post("/v1/money/payments/challenge", func(w http.ResponseWriter, req *http.Request) {
		ws, agentID, ok := caller(w, req, moneyRoles...)
		if !ok {
			return
		}
		if agentID != "" {
			writeJSONErr(w, http.StatusForbidden, "an agent's own key pays by its rules and signs nothing: only the owner or an admin signs a payment")
			return
		}
		var in economy.OutsidePayment
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be the payment: {"payee_id", "amount_minor", "currency", "reference", "idempotency_key"}`)
			return
		}
		if k := req.Header.Get("Idempotency-Key"); k != "" {
			in.IdempotencyKey = k
		}
		payeeID, ok := payee(w, req, ws, in)
		if !ok {
			return
		}
		c, creds, err := bank.PaymentChallenge(req.Context(), ws, economy.OutsidePayment{AccountID: in.AccountID, PayeeID: payeeID,
			AmountMinor: in.AmountMinor, Currency: in.Currency, Funding: in.Funding, Reference: in.Reference, IdempotencyKey: in.IdempotencyKey,
			QuoteID: in.QuoteID})
		if err != nil {
			writePaymentErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"challenge": c, "allow_credentials": creds, "user_verification": "required"})
	})
	r.Post("/v1/money/payments/quote", func(w http.ResponseWriter, req *http.Request) {
		ws, agentID, ok := caller(w, req, moneyRoles...)
		if !ok {
			return
		}
		var in economy.OutsidePayment
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"payee_id", "amount_minor", "currency"}`)
			return
		}
		payeeID, ok := payee(w, req, ws, in)
		if !ok {
			return
		}
		q, err := bank.QuoteInternational(req.Context(), ws, economy.OutsidePayment{AccountID: in.AccountID, AgentID: agentID, PayeeID: payeeID,
			AmountMinor: in.AmountMinor, Currency: in.Currency, Funding: in.Funding})
		if err != nil {
			writePaymentErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusCreated, q)
	})
	r.Get("/v1/money/payments", func(w http.ResponseWriter, req *http.Request) {
		ws, agentID, ok := caller(w, req)
		if !ok {
			return
		}
		if agentID == "" {
			agentID = req.URL.Query().Get("agent_id")
		}
		list, err := bank.OutsidePayments(req.Context(), ws, agentID)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"payments": list})
	})
	r.Get("/v1/money/payments/{id}", func(w http.ResponseWriter, req *http.Request) {
		ws, agentID, ok := caller(w, req)
		if !ok {
			return
		}
		p, err := bank.RefreshOutsidePayment(req.Context(), ws, agentID, chi.URLParam(req, "id"))
		if err != nil {
			writePaymentErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, p)
	})
	r.Get("/v1/money/payments/{id}/entry", func(w http.ResponseWriter, req *http.Request) {
		ws, agentID, ok := caller(w, req)
		if !ok {
			return
		}
		e, err := bank.OutsidePaymentEntry(req.Context(), ws, agentID, chi.URLParam(req, "id"))
		if err != nil {
			writePaymentErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, e)
	})
}

func writePaymentErr(w http.ResponseWriter, err error) {
	switch {
	case writeMoneyKindRefusal(w, err): // B59.42
	case errors.Is(err, economy.ErrOutsidePayment):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, economy.ErrOutsidePaymentNotFound), errors.Is(err, economy.ErrPayeeNotFound),
		errors.Is(err, economy.ErrMoneyAccountNotFound), errors.Is(err, economy.ErrAgentNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrPayeeUnconfirmed), errors.Is(err, economy.ErrPayeeCoolingOff), errors.Is(err, economy.ErrAddressProofNeeded), errors.Is(err, economy.ErrAgentFunds), errors.Is(err, economy.ErrIdempotencyKeyReused),
		errors.Is(err, economy.ErrMoneyAccountNotOpen), errors.Is(err, economy.ErrQuote), errors.Is(err, economy.ErrPayeeNameShared),
		errors.Is(err, economy.ErrPaymentNotPosted), errors.Is(err, economy.ErrPayeeCannotBePaid):
		writeJSONErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, economy.ErrAgentRule), errors.Is(err, economy.ErrApprovalRequired), errors.Is(err, economy.ErrCapabilityNotCleared),
		errors.Is(err, economy.ErrPaymentUnsigned), errors.Is(err, economy.ErrKeyBeforeLivePayment), errors.Is(err, passkey.ErrInvalid),
		errors.As(err, new(*screening.Refusal)):
		writeJSONErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, partners.ErrScreeningUnavailable), errors.Is(err, economy.ErrAccountNotOpened):
		writeJSONErr(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
	}
}
