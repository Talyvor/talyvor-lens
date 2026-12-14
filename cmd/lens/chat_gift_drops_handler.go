package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/screening"
)

// B68.42 — gift drops in a group, equal shares claimed once each (internal/economy/gift_drops.go). Talyvor Chat Phase 3.
//
//	POST /v1/chat/groups/{groupID}/gifts/challenge  {total_minor, currency, shares, expires_at, account_id, funding,
//	                                                note, idempotency_key}  the challenge a drop is signed over, naming
//	                                                the group, the total, the currency, the shares and the expiry
//	POST /v1/chat/groups/{groupID}/gifts            {…, assertion}  drop it, signed once with Face ID or the passkey —
//	                                                201; nothing moves until a share is claimed
//	GET  /v1/chat/gifts/{dropID}                    the drop as one of the chat's people reads it: the card the thread
//	                                                draws (total, share, shares left, until when, may_claim)
//	POST /v1/chat/gifts/{dropID}/claim              claim one share: a payment from the sender to the claimer through
//	                                                pay-a-person, under the signed drop — 201
//
// A claimer refused by screening reads only that the share can't be paid to them just now. Each is the person's own,
// by their own session: an agent's key, or a role's, is 403 (chatPerson). Anyone not in the
// chat is 404. Logs count only.

type giftDropBank interface {
	GiftDropChallenge(ctx context.Context, senderWS, userID string, groupID []byte, d economy.GiftDropDraft) (string, []string, error)
	DropGift(ctx context.Context, senderWS, userID string, groupID []byte, d economy.GiftDropDraft, a *passkey.Assertion) (economy.GiftDrop, error)
	GiftDropOf(ctx context.Context, userID, dropID string) (economy.GiftDrop, error)
	ClaimGiftDrop(ctx context.Context, userID, dropID string) (economy.GiftClaim, economy.GiftDrop, error)
}

func writeGiftDropErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrGiftDrop):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, economy.ErrGiftDropNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, economy.ErrGiftDropAgent), errors.Is(err, economy.ErrGiftOwnClaim), errors.Is(err, economy.ErrGiftDropKey),
		errors.Is(err, economy.ErrGiftDropUnsigned), errors.Is(err, economy.ErrGiftClaimerUnverified):
		writeJSONErr(w, http.StatusForbidden, err.Error())
	case errors.As(err, new(*screening.Refusal)): // the claimer is the one screened: they read no case of theirs
		writeJSONErr(w, http.StatusForbidden, "this share can't be paid to you just now")
	case errors.Is(err, economy.ErrGiftClaimed), errors.Is(err, economy.ErrGiftDropExpired), errors.Is(err, economy.ErrGiftDropEmpty),
		errors.Is(err, economy.ErrGiftUnpaid):
		writeJSONErr(w, http.StatusConflict, err.Error())
	default:
		writePersonPaymentErr(w, err)
	}
}

func mountGiftDropRoutes(r chi.Router, bank giftDropBank) {
	money := r.With(moneyBody) // B50.65: a money route's body is small
	type dropBody struct {
		economy.GiftDropDraft
		Assertion *passkey.Assertion `json:"assertion"`
	}
	body := func(w http.ResponseWriter, req *http.Request) (group []byte, in dropBody, ok bool) {
		err := json.NewDecoder(req.Body).Decode(&in)
		group, err1 := passkey.Decode64(chi.URLParam(req, "groupID"))
		if err != nil || err1 != nil || len(group) == 0 {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"total_minor", "currency", "shares", "expires_at", "account_id", "funding", "note", "idempotency_key"}, the group id base64url`)
			return nil, in, false
		}
		if k := req.Header.Get("Idempotency-Key"); k != "" {
			in.IdempotencyKey = k
		}
		return group, in, true
	}
	money.Post("/v1/chat/groups/{groupID}/gifts/challenge", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		group, in, ok := body(w, req)
		if !ok {
			return
		}
		c, creds, err := bank.GiftDropChallenge(req.Context(), ws, user, group, in.GiftDropDraft)
		if err != nil {
			writeGiftDropErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"challenge": c, "allow_credentials": creds, "user_verification": "required"})
	}))
	money.Post("/v1/chat/groups/{groupID}/gifts", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		group, in, ok := body(w, req)
		if !ok {
			return
		}
		d, err := bank.DropGift(req.Context(), ws, user, group, in.GiftDropDraft, in.Assertion)
		if err != nil {
			writeGiftDropErr(w, err)
			return
		}
		slog.Info("gift drop: dropped")
		writeJSONOK(w, http.StatusCreated, d)
	}))
	r.Get("/v1/chat/gifts/{dropID}", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		d, err := bank.GiftDropOf(req.Context(), user, chi.URLParam(req, "dropID"))
		if err != nil {
			writeGiftDropErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, d)
	}))
	money.Post("/v1/chat/gifts/{dropID}/claim", chatPerson(func(w http.ResponseWriter, req *http.Request, _, user string) {
		c, d, err := bank.ClaimGiftDrop(req.Context(), user, chi.URLParam(req, "dropID"))
		if err != nil {
			writeGiftDropErr(w, err)
			return
		}
		slog.Info("gift drop: claimed")
		writeJSONOK(w, http.StatusCreated, map[string]any{"claim": c, "gift": d})
	}))
}
