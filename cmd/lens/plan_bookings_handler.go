package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/partners"
)

// B69.8 — tickets and booking codes kept in the plan (internal/economy/booking_tickets.go):
//
//	GET /v1/workspaces/{wsID}/plans/{planID}/bookings                                    {"bookings": [...]}: each booked
//	                                                                                     item, its service, its booking
//	                                                                                     code and its tickets (whose name,
//	                                                                                     file name, type, size)
//	GET /v1/workspaces/{wsID}/plans/{planID}/bookings/{bookingID}/tickets/{ticketID}     the ticket's file, to download
//
// Only the workspace's owner, signed in, or the operator: no key, an agent's own included, reaches a booking code or a
// ticket (403), and another workspace's plan answers 404. Answered no-store. Logs ids only, never a code or a file.
//
// B69.12 — a later refund goes back to the people who paid, in the same shares (internal/economy/service_refunds.go):
//
//	POST /v1/workspaces/{wsID}/plans/{planID}/bookings/{bookingID}/test-refund   {amount_minor, currency}: in Sandbox,
//	                                                                             the test service refunds the item, as
//	                                                                             its callback would (201; the same
//	                                                                             amount again is the same refund: 200)
//
// Paid from the plan's pot, it goes back to the people who paid for the item, in the same shares, with a receipt in
// the group; paid by the owner alone, to the agent's account. Owner only, as above. Logs ids and counts only.

type planBookingBank interface {
	PlanBookings(ctx context.Context, workspaceID, planID string) ([]economy.PlanBooking, error)
	OpenBookingTicket(ctx context.Context, workspaceID, planID, bookingID, ticketID string) (economy.BookingTicket, []byte, error)
	TestServiceRefund(ctx context.Context, workspaceID, planID, bookingID string, amount partners.Money) (economy.ServiceRefund, bool, error)
}

// bookingOwnerOnly admits the workspace owner's signed-in session (a token carrying auth.ScopeKeys, which no key can
// be given) or the operator, and refuses every key 403.
func bookingOwnerOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		actx := auth.GetAuthContext(req.Context())
		if actx == nil || actx.AuthMethod == auth.MethodWorkspaceKey || actx.AuthMethod == auth.MethodSessionKey ||
			!actx.HasScope(auth.ScopeKeys) {
			writeJSONErr(w, http.StatusForbidden, "only the workspace's owner, signed in, reads booking codes and tickets")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, req)
	}
}

func writeBookingErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, economy.ErrPlanNotFound), errors.Is(err, economy.ErrBookingNotFound):
		writeJSONErr(w, http.StatusNotFound, "not found")
	case errors.Is(err, economy.ErrBookingNoCustody):
		writeJSONErr(w, http.StatusServiceUnavailable, "bookings cannot be read here yet")
	case errors.Is(err, economy.ErrServiceRefund):
		writeJSONErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, economy.ErrServiceNotYet), errors.Is(err, partners.ErrServiceNotYet):
		writeJSONErr(w, http.StatusConflict, "this service does not refund here yet")
	case errors.Is(err, partners.ErrServiceUnavailable):
		writeJSONErr(w, http.StatusBadGateway, "the service did not answer; nothing was refunded")
	case errors.Is(err, economy.ErrPersonCannotBePaid):
		writePersonPaymentErr(w, err)
	default:
		slog.Error("plan bookings: read failed", slog.String("error_kind", "store"))
		writeJSONErr(w, http.StatusInternalServerError, "the bookings could not be read")
	}
}

func mountPlanBookingRoutes(r chi.Router, bank planBookingBank) {
	r.Get("/v1/workspaces/{wsID}/plans/{planID}/bookings", bookingOwnerOnly(func(w http.ResponseWriter, req *http.Request) {
		out, err := bank.PlanBookings(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "planID"))
		if err != nil {
			writeBookingErr(w, err)
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"bookings": out})
	}))
	r.Get("/v1/workspaces/{wsID}/plans/{planID}/bookings/{bookingID}/tickets/{ticketID}", bookingOwnerOnly(func(w http.ResponseWriter, req *http.Request) {
		t, data, err := bank.OpenBookingTicket(req.Context(), chi.URLParam(req, "wsID"), chi.URLParam(req, "planID"),
			chi.URLParam(req, "bookingID"), chi.URLParam(req, "ticketID"))
		if err != nil {
			writeBookingErr(w, err)
			return
		}
		w.Header().Set("Content-Type", t.ContentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": t.FileName}))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}))
	r.With(moneyBody).Post("/v1/workspaces/{wsID}/plans/{planID}/bookings/{bookingID}/test-refund", bookingOwnerOnly(func(w http.ResponseWriter, req *http.Request) {
		var in partners.Money
		dec := json.NewDecoder(req.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil || in.Minor <= 0 || in.Currency == "" {
			writeJSONErr(w, http.StatusBadRequest, `body must be {"amount_minor", "currency"}`)
			return
		}
		wsID, bookingID := chi.URLParam(req, "wsID"), chi.URLParam(req, "bookingID")
		out, replayed, err := bank.TestServiceRefund(req.Context(), wsID, chi.URLParam(req, "planID"), bookingID, in)
		if err != nil {
			writeBookingErr(w, err)
			return
		}
		code := http.StatusCreated
		if replayed {
			code = http.StatusOK
		}
		slog.Info("plan bookings: a refund taken", "workspace_id", wsID, "booking_id", bookingID, "returns", len(out.Returns), "replayed", replayed)
		writeJSONOK(w, code, map[string]any{"refund": out, "replayed": replayed})
	}))
}
