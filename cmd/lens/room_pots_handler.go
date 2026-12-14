package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/rooms"
)

// B68.41 — a group's pot on its Room's wallet (internal/rooms/pots.go, internal/economy/room_pots.go). Talyvor Chat
// Phase 3, CHAT-DESIGN.md section 8, screen 6.
//
//	POST /v1/rooms/{roomID}/pot              {currency, goal_minor, split: equal|set, shares: {workspace: bps}}  the
//	                                         room's owner opens its pot — 201; another member 403, anyone else 404,
//	                                         a room with its pot 409
//	POST /v1/chat/groups/{groupID}/pot       {title, currency, goal_minor, split, shares}  an admin of a group chat
//	                                         without a room opens its pot, by their own session: a private Room owned
//	                                         by them, its group the chat, its people the chat's — 201 with the pot
//	GET  /v1/rooms/{roomID}/pot              the pot as one of the room's members reads it: its currency, goal and
//	                                         split line, what it holds, and who added what — never anyone's balance;
//	                                         the owner also reads what is no one's share. 404 to anyone else
//	POST /v1/rooms/{roomID}/pot/add/challenge  {amount_minor, account_id, note, funding, idempotency_key}  the challenge
//	                                         an add is signed over: exactly pay-a-person's, over the same fields
//	POST /v1/rooms/{roomID}/pot/add          {…, assertion}  a member's add: a payment to the pot's owner into the
//	                                         room's wallet through pay-a-person, recorded as their share — 201
//	POST /v1/rooms/{roomID}/pot/pay          {to, amount_minor, note, funding, idempotency_key}  pay a person from the
//	                                         pot: the owner, or a member given may_spend, under the wallet's rules
//	POST /v1/rooms/{roomID}/pot/return       {close}  the owner pays each payer back their part of what is left,
//	                                         rounded down; with close the pot takes nothing more
//
// Adds and pays are the account's owner's or an admin's (or a finance role's, as every payment); an agent's own key is
// 403 on each. Logs count only.

type potBank interface {
	AgentOfKey(ctx context.Context, scopedKeyID string) (agentID, workspaceID string, err error)
	OpenPotAccount(ctx context.Context, pot economy.RoomPot) error
	PotLedger(ctx context.Context, pot economy.RoomPot, viewer string) (economy.PotLedger, error)
	PotAddChallenge(ctx context.Context, payerWS string, pot economy.RoomPot, in economy.PersonPayment) (string, []string, error)
	AddToPotSigned(ctx context.Context, payerWS, payerPerson string, pot economy.RoomPot, in economy.PersonPayment, a *passkey.Assertion) (economy.PersonPayment, error)
	PayPerson(ctx context.Context, workspaceID string, in economy.PersonPayment) (economy.PersonPayment, error)
	ReturnPot(ctx context.Context, pot economy.RoomPot, key string) (economy.PotReturn, error)
}

func writeRoomPotErr(w http.ResponseWriter, err error) {
	switch {
	case writeRoomPlanLimit(w, err):
	case errors.Is(err, rooms.ErrInvalid), errors.Is(err, economy.ErrPotReturn), errors.Is(err, economy.ErrPotOwnAdd):
		writeJSONErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, rooms.ErrNotFound):
		writeJSONErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, rooms.ErrForbidden):
		writeJSONErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, rooms.ErrConflict), errors.Is(err, economy.ErrPotNotOpen):
		writeJSONErr(w, http.StatusConflict, err.Error())
	default:
		writePersonPaymentErr(w, err)
	}
}

func mountRoomPotRoutes(r chi.Router, store *rooms.Store, bank potBank) {
	opened := func(w http.ResponseWriter, ctx context.Context, p rooms.Pot) {
		if err := bank.OpenPotAccount(ctx, p.Money()); err != nil {
			writeRoomPotErr(w, err)
			return
		}
		slog.Info("room pot: opened")
		writeJSONOK(w, http.StatusCreated, p)
	}
	r.Post("/v1/rooms/{roomID}/pot", roomActorOnly(func(w http.ResponseWriter, req *http.Request) {
		ws, _ := auth.WorkspaceIdentity(req.Context())
		var in rooms.PotDraft
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"currency", "goal_minor", "split", "shares"}`)
			return
		}
		user := ""
		if actx := auth.GetAuthContext(req.Context()); actx != nil {
			user = actx.UserID
		}
		p, err := store.OpenPot(req.Context(), ws, user, chi.URLParam(req, "roomID"), in)
		if err != nil {
			writeRoomPotErr(w, err)
			return
		}
		opened(w, req.Context(), p)
	}))
	r.Post("/v1/chat/groups/{groupID}/pot", chatPerson(func(w http.ResponseWriter, req *http.Request, ws, user string) {
		var in rooms.GroupPotDraft
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in)
		group, err1 := passkey.Decode64(chi.URLParam(req, "groupID"))
		if err != nil || err1 != nil || len(group) == 0 {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"title", "currency", "goal_minor", "split", "shares"}, the group id base64url`)
			return
		}
		p, err := store.OpenGroupPot(req.Context(), ws, user, group, in)
		if err != nil {
			writeRoomPotErr(w, err)
			return
		}
		opened(w, req.Context(), p)
	}))
	r.Get("/v1/rooms/{roomID}/pot", func(w http.ResponseWriter, req *http.Request) {
		ws, _ := auth.WorkspaceIdentity(req.Context())
		p, err := store.Pot(req.Context(), ws, chi.URLParam(req, "roomID"))
		if err != nil {
			writeRoomPotErr(w, err)
			return
		}
		l, err := bank.PotLedger(req.Context(), p.Money(), ws)
		if err != nil {
			writeRoomPotErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"pot": p, "held": l.Held, "shares": l.Shares, "remainder": l.Remainder})
	})

	money := r.With(moneyBody) // B50.65: a money route's body is small
	// payer is the workspace adding to or paying from the pot, as pay-a-person admits it: never an agent's own key.
	payer := func(w http.ResponseWriter, req *http.Request) (ws string, p rooms.Pot, ok bool) {
		ws, agentID, ok := moneyCaller(w, req, bank.AgentOfKey, moneyRoles...)
		if !ok {
			return "", p, false
		}
		if agentID != "" {
			writeJSONErr(w, http.StatusForbidden, "an agent's own key adds nothing to a pot and pays nothing from it: only a person does")
			return "", p, false
		}
		p, err := store.Pot(req.Context(), ws, chi.URLParam(req, "roomID"))
		if err != nil {
			writeRoomPotErr(w, err)
			return "", p, false
		}
		return ws, p, true
	}
	addBody := func(w http.ResponseWriter, req *http.Request) (personPaymentBody, bool) {
		var in personPaymentBody
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"amount_minor", "account_id", "note", "funding", "idempotency_key"}`)
			return in, false
		}
		return in, true
	}
	money.Post("/v1/rooms/{roomID}/pot/add/challenge", func(w http.ResponseWriter, req *http.Request) {
		ws, p, ok := payer(w, req)
		if !ok {
			return
		}
		in, ok := addBody(w, req)
		if !ok {
			return
		}
		c, creds, err := bank.PotAddChallenge(req.Context(), ws, p.Money(), in.payment(req, ""))
		if err != nil {
			writeRoomPotErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"challenge": c, "allow_credentials": creds, "user_verification": "required"})
	})
	money.Post("/v1/rooms/{roomID}/pot/add", func(w http.ResponseWriter, req *http.Request) {
		ws, p, ok := payer(w, req)
		if !ok {
			return
		}
		if why := p.WhyNotAdd(); why != "" {
			writeJSONErr(w, http.StatusConflict, why)
			return
		}
		in, ok := addBody(w, req)
		if !ok {
			return
		}
		person := ""
		if actx := auth.GetAuthContext(req.Context()); actx != nil {
			person = actx.UserID
		}
		paid, err := bank.AddToPotSigned(req.Context(), ws, person, p.Money(), in.payment(req, ""), in.Assertion)
		if err != nil {
			writeRoomPotErr(w, err)
			return
		}
		slog.Info("room pot: added")
		writeJSONOK(w, http.StatusCreated, map[string]any{"payment": paid, "split_line": p.SplitLine})
	})
	money.Post("/v1/rooms/{roomID}/pot/pay", func(w http.ResponseWriter, req *http.Request) {
		ws, p, ok := payer(w, req)
		if !ok {
			return
		}
		var in personPaymentBody
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"to", "amount_minor", "note", "funding", "idempotency_key"}`)
			return
		}
		sp, err := store.MaySpend(req.Context(), ws, p.RoomID)
		if err != nil {
			writeRoomPotErr(w, err)
			return
		}
		pay := in.payment(req, sp.WalletAgentID)
		if c := strings.ToUpper(strings.TrimSpace(pay.Currency)); c != "" && c != p.Currency {
			writeJSONErr(w, http.StatusBadRequest, "this pot is held in "+p.Currency+", not "+c)
			return
		}
		// The wallet's own payment, under its rules; each member's key is their own.
		pay.Currency, pay.AccountID = p.Currency, ""
		if pay.IdempotencyKey != "" {
			pay.IdempotencyKey = "pot:" + ws + ":" + pay.IdempotencyKey
		}
		paid, err := bank.PayPerson(sp.Context(req.Context()), sp.OwnerWorkspaceID, pay)
		if err != nil {
			writeRoomPotErr(w, err)
			return
		}
		slog.Info("room pot: paid from")
		writeJSONOK(w, http.StatusCreated, paid)
	})
	money.Post("/v1/rooms/{roomID}/pot/return", roomActorOnly(func(w http.ResponseWriter, req *http.Request) {
		ws, _ := auth.WorkspaceIdentity(req.Context())
		var in struct {
			Close          bool   `json:"close"`
			IdempotencyKey string `json:"idempotency_key"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"close", "idempotency_key"}`)
			return
		}
		if k := req.Header.Get("Idempotency-Key"); k != "" {
			in.IdempotencyKey = k
		}
		p, err := store.Pot(req.Context(), ws, chi.URLParam(req, "roomID"))
		if err != nil {
			writeRoomPotErr(w, err)
			return
		}
		if !p.Owner {
			writeJSONErr(w, http.StatusForbidden, "only the pot's owner returns it")
			return
		}
		out, err := bank.ReturnPot(req.Context(), p.Money(), in.IdempotencyKey)
		if err != nil {
			writeRoomPotErr(w, err)
			return
		}
		if in.Close {
			if err := store.ClosePot(req.Context(), p.RoomID); err != nil {
				writeRoomPotErr(w, err)
				return
			}
		}
		slog.Info("room pot: returned", "payers", len(out.Returned))
		writeJSONOK(w, http.StatusOK, out)
	}))
}
