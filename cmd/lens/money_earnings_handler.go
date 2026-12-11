package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/rooms"
	"github.com/talyvor/lens/internal/storedanswers"
)

// B46.11 — earnings paid out on the money layer (economy/money_earnings_payouts.go, rooms/payouts.go).
//
//	PUT  /v1/money/payout-details    {asset, holder, iban, bic} or {asset: "USDC", holder, network: "base", address},
//	                                 country: where the workspace is paid in that asset; its holder is verified by the
//	                                 money layer's partner, and payouts held for want of verified details are paid
//	GET  /v1/money/payout-details    the workspace's payout details, each asset's, and whether they are verified
//	POST /v1/money/payout-details/address-proof {"signature": "0x…"} — B48.7: the workspace proves, once, that it holds
//	                                 the key of its self-hosted USDC payout address, with its personal_sign of the message
//	                                 a payout held for it names; earnings held for it are paid. A wrong signature is 403
//	GET  /v1/money/earnings-payouts  the payouts the workspace made or was paid, newest first: a sale, a Room's split
//	                                 or a royalty, its agreement, and held, pending, completed, failed or returned
//	                                 (?format=csv: the same list as a CSV, B28.332)
//	POST /v1/rooms/{roomID}/payouts  {amount_minor, currency, shares}, with an Idempotency-Key: the room's owner pays
//	                                 out of the room's wallet to its members as the room's terms split it — equal, by
//	                                 votes, or shares the owner decides ({member workspace: basis points}, summing to
//	                                 10000). Each member is paid once; one without verified details is held, not paid.
//	                                 B68.69: signed, as pay-a-person is — once the workspace has a passkey or device key,
//	                                 the body carries "assertion", its signature over the challenge below; unsigned, or
//	                                 signed over another payout, it is 403 and nothing moves
//	POST /v1/rooms/{roomID}/payouts/challenge  the same body and Idempotency-Key: the challenge that payout is signed
//	                                 over, the passkeys that may sign it (its device keys sign it too), and the split signed
//
// Only the workspace's owner or an admin saves payout details or pays out a room. Mounted in the authed group.

type moneyEarningsBank interface {
	SavePayoutDetails(ctx context.Context, workspaceID string, d economy.PayoutDetails) (economy.PayoutDetails, error)
	PayoutDetailsOf(ctx context.Context, workspaceID string) ([]economy.PayoutDetails, error)
	EarningsPayouts(ctx context.Context, workspaceID string) ([]economy.EarningsPayout, error)
	EarningsPayoutChallenge(ctx context.Context, workspaceID string, e economy.Earnings) (string, []string, error)
	PayEarningsSigned(ctx context.Context, workspaceID string, e economy.Earnings, a *passkey.Assertion) ([]economy.EarningsPayout, error)
	ProvePayoutAddress(ctx context.Context, workspaceID string, sig []byte) error
}

type roomSplitter interface {
	Split(ctx context.Context, roomID, callerWS, key string, in rooms.SplitPayout) (economy.Earnings, error)
}

func writeEarningsErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrPayoutDetails), errors.Is(err, economy.ErrEarningsPayout), errors.Is(err, rooms.ErrInvalid):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, rooms.ErrNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, rooms.ErrForbidden):
		writeJSONErr(w, http.StatusForbidden, "only the room's owner pays out its earnings")
	case errors.Is(err, rooms.ErrConflict):
		writeJSONErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, economy.ErrEarningsPayoutUnsigned):
		writeJSONErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, economy.ErrAgentWalletsOff):
		writeJSONErr(w, http.StatusServiceUnavailable, err.Error())
	default:
		writePaymentErr(w, err)
	}
}

func mountMoneyEarningsRoutes(r chi.Router, bank moneyEarningsBank, roomsStore roomSplitter) {
	owner := func(w http.ResponseWriter, req *http.Request) (string, bool) {
		ws, _ := auth.WorkspaceIdentity(req.Context())
		if _, ok := storedanswers.OwnerOrAdmin(req.Context()); ws == "" || !ok {
			writeJSONErr(w, http.StatusForbidden, "only the workspace's owner or an admin does this")
			return "", false
		}
		return ws, true
	}
	r.Put("/v1/money/payout-details", func(w http.ResponseWriter, req *http.Request) {
		ws, ok := owner(w, req)
		if !ok {
			return
		}
		var d economy.PayoutDetails
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 8<<10)).Decode(&d); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"asset", "holder", "iban", "bic"} or {"asset": "USDC", "holder", "network": "base", "address"}`)
			return
		}
		d, err := bank.SavePayoutDetails(req.Context(), ws, d)
		if err != nil {
			writeEarningsErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, d)
	})
	r.Get("/v1/money/payout-details", func(w http.ResponseWriter, req *http.Request) {
		ws, ok := owner(w, req)
		if !ok {
			return
		}
		list, err := bank.PayoutDetailsOf(req.Context(), ws)
		if err != nil {
			writeEarningsErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"payout_details": list})
	})
	r.Post("/v1/money/payout-details/address-proof", func(w http.ResponseWriter, req *http.Request) {
		ws, ok := owner(w, req)
		if !ok {
			return
		}
		var in struct {
			Signature string `json:"signature"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, req.Body, 8<<10)).Decode(&in)
		sig, _ := hex.DecodeString(strings.TrimPrefix(in.Signature, "0x"))
		switch err := bank.ProvePayoutAddress(req.Context(), ws, sig); {
		case errors.Is(err, economy.ErrAddressProof):
			writeJSONErr(w, http.StatusForbidden, err.Error())
		case err != nil:
			writeEarningsErr(w, err)
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"proved": true})
		}
	})
	r.Get("/v1/money/earnings-payouts", func(w http.ResponseWriter, req *http.Request) {
		ws, ok := owner(w, req)
		if !ok {
			return
		}
		list, err := bank.EarningsPayouts(req.Context(), ws)
		if err != nil {
			writeEarningsErr(w, err)
			return
		}
		if wantsCSV(req) {
			writeListCSV(w, "earnings-payouts", list)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"payouts": list})
	})
	// split is the room payout a request asks for, as its terms split it, and the signature it carries.
	split := func(w http.ResponseWriter, req *http.Request) (string, economy.Earnings, *passkey.Assertion, bool) {
		ws, ok := owner(w, req)
		if !ok {
			return "", economy.Earnings{}, nil, false
		}
		var in struct {
			rooms.SplitPayout
			Assertion *passkey.Assertion `json:"assertion"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 32<<10)).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"amount_minor", "currency", "shares", "assertion"}`)
			return "", economy.Earnings{}, nil, false
		}
		e, err := roomsStore.Split(req.Context(), chi.URLParam(req, "roomID"), ws, req.Header.Get("Idempotency-Key"), in.SplitPayout)
		if err != nil {
			writeEarningsErr(w, err)
			return "", economy.Earnings{}, nil, false
		}
		return ws, e, in.Assertion, true
	}
	r.Post("/v1/rooms/{roomID}/payouts/challenge", func(w http.ResponseWriter, req *http.Request) {
		ws, e, _, ok := split(w, req)
		if !ok {
			return
		}
		c, creds, err := bank.EarningsPayoutChallenge(req.Context(), ws, e)
		if err != nil {
			writeEarningsErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"challenge": c, "allow_credentials": creds, "user_verification": "required",
			"agreement": e.Agreement, "shares": e.Shares})
	})
	r.Post("/v1/rooms/{roomID}/payouts", func(w http.ResponseWriter, req *http.Request) {
		ws, e, a, ok := split(w, req)
		if !ok {
			return
		}
		paid, err := bank.PayEarningsSigned(req.Context(), ws, e, a)
		if err != nil {
			writeEarningsErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"agreement": e.Agreement, "payouts": paid})
	})
}
