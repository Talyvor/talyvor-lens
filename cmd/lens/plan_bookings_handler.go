package main

import (
	"context"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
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

type planBookingBank interface {
	PlanBookings(ctx context.Context, workspaceID, planID string) ([]economy.PlanBooking, error)
	OpenBookingTicket(ctx context.Context, workspaceID, planID, bookingID, ticketID string) (economy.BookingTicket, []byte, error)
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
}
