package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/monitoring"
	"github.com/talyvor/lens/internal/screening"
)

// screening_handler.go — B30.6: SANCTIONS SCREENING, AS THE OPERATOR SEES IT.
//
//	GET  /v1/admin/screening                       each sanctions list — entries, when it was loaded, and a failed
//	                                               download's reason (stale) — and the compliance cases, newest
//	                                               first — transaction monitoring's too (B30.7, status open) — only
//	                                               those in ?status= when it is given
//	POST /v1/admin/screening/cases/{caseID}/release a held case's close match is not them: the money may move on retry
//	POST /v1/admin/screening/cases/{caseID}/refuse  it is them: the money never moves
//
// The decision records who made it: the operator X-Talyvor-Operator names, or "admin". Since B30.8 a decision is
// behind requireStepUp, which needs that name, and is an operator audit row on the case.

// screeningLists is what the operator reads of the lists: *screening.Store.
type screeningLists interface {
	Lists(ctx context.Context) ([]screening.ListStatus, error)
	ThresholdBPS() int
}

// screeningCases is the compliance cases: *screening.Screener.
type screeningCases interface {
	Cases(ctx context.Context, status string, limit int) ([]screening.Case, error)
	Decide(ctx context.Context, id string, release bool, by, note string) (screening.Case, error)
}

func newScreeningOverviewHandler(lists screeningLists, cases screeningCases) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		status := strings.TrimSpace(req.URL.Query().Get("status"))
		switch status {
		case "", screening.CaseBlocked, screening.CaseHeld, screening.CaseReleased, screening.CaseRefused, monitoring.CaseOpen:
		default:
			writeJSONErr(w, http.StatusBadRequest, "status is blocked, held, released, refused or open")
			return
		}
		ls, err := lists.Lists(req.Context())
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		cs, err := cases.Cases(req.Context(), status, 500)
		if err != nil {
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSONOK(w, http.StatusOK, map[string]any{"lists": ls, "cases": cs, "fuzzy_threshold_bps": lists.ThresholdBPS()})
	})
}

func newScreeningDecideHandler(cases screeningCases, release bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Note string `json:"note"`
		}
		if req.ContentLength != 0 {
			if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 16<<10)).Decode(&in); err != nil {
				writeJSONErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
				return
			}
		}
		by := strings.TrimSpace(req.Header.Get(moderatorOperatorHeader))
		if by == "" {
			by = "admin"
		}
		c, err := cases.Decide(req.Context(), chi.URLParam(req, "caseID"), release, by, strings.TrimSpace(in.Note))
		switch {
		case errors.Is(err, screening.ErrCaseNotFound):
			writeJSONErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, screening.ErrCaseDecided):
			writeJSONErr(w, http.StatusConflict, err.Error())
		case err != nil:
			writeJSONErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSONOK(w, http.StatusOK, map[string]any{"case": c})
		}
	})
}

// operatorAlerter delivers an alert to the operator: *modelwatch.WebhookNotifier, at LENS_OPERATOR_ALERT_WEBHOOK_URL.
type operatorAlerter interface {
	NotifyAs(ctx context.Context, kind, source, subject, body string) error
}

// sanctionsListAlert alerts the operator when a sanctions list does not download: at once, again when what failed
// changes, and otherwise once a day while it keeps failing (a failed list is retried each hour).
type sanctionsListAlert struct {
	sink    operatorAlerter // nil when no sink is configured: the failure is only logged
	lastMsg string
	lastAt  time.Time
	staleAt time.Time // when the operator was last told the lists are stale
}

// tooOld alerts the operator that the lists are stale and payments are held (B37.4): at most once an hour while they
// stay so. age is -1 while a list has never downloaded.
// shortcut: the hour is this leader's memory, so a new leader may alert again within it; persist it if that is noisy.
func (a *sanctionsListAlert) tooOld(ctx context.Context, age time.Duration, now time.Time) {
	how := "a sanctions list has never downloaded"
	if age >= 0 {
		how = fmt.Sprintf("the sanctions lists are %d h old", int64(age/time.Hour))
	}
	slog.Error("screening: " + how + "; every payment in or out is held for an operator until they download")
	if now.Sub(a.staleAt) < time.Hour {
		return
	}
	if a.sink == nil {
		slog.Error("screening: no operator alert sink is configured (LENS_OPERATOR_ALERT_WEBHOOK_URL and LENS_OPERATOR_ALERT_WEBHOOK_SECRET); nobody is told payments are held")
		return
	}
	if err := a.sink.NotifyAs(ctx, "sanctions_lists_too_old", "lens/internal/screening",
		"Payments are held: the sanctions lists are out of date",
		"Every payment in or out is held for an operator, because "+how+" (LENS_SCREENING_MAX_AGE_HOURS). "+
			"Release or refuse each at GET /v1/admin/screening."); err != nil {
		slog.Error("screening: the operator alert did not send", "err", err)
		return
	}
	a.staleAt = now
}

func (a *sanctionsListAlert) failed(ctx context.Context, err error, now time.Time) {
	slog.Error("screening: a sanctions list did not download; the copy already loaded stays in force", "err", err)
	msg := err.Error()
	if msg == a.lastMsg && now.Sub(a.lastAt) < 24*time.Hour {
		return
	}
	if a.sink == nil {
		slog.Error("screening: no operator alert sink is configured (LENS_OPERATOR_ALERT_WEBHOOK_URL and LENS_OPERATOR_ALERT_WEBHOOK_SECRET); nobody is told the sanctions list is stale")
		return
	}
	if nerr := a.sink.NotifyAs(ctx, "sanctions_list_stale", "lens/internal/screening",
		"A sanctions list did not download",
		"Payments are still screened, against the copy already loaded. "+msg+". See GET /v1/admin/screening."); nerr != nil {
		slog.Error("screening: the operator alert did not send", "err", nerr)
		return
	}
	a.lastMsg, a.lastAt = msg, now
}

// refreshSanctionsLists keeps the sanctions lists current: each is downloaded once a day, and a failed download keeps
// the copy in force, alerts the operator, and is shown stale at GET /v1/admin/screening until one succeeds. While the
// lists are fresh, the account holders queued for them are screened (B30.149) — the first run, every account there was;
// and once a refresh has moved the lists, every account holder is screened again against them, and any account never
// screened is queued (B30.154).
func refreshSanctionsLists(ctx context.Context, store *screening.Store, alert *sanctionsListAlert, holders *screening.Screener) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		if err := store.RefreshDue(ctx); err != nil {
			alert.failed(ctx, err, time.Now())
		}
		if age, stale, err := store.ListsAge(ctx); err != nil {
			slog.Error("screening: could not read how old the sanctions lists are", "err", err)
		} else if stale {
			alert.tooOld(ctx, age, time.Now())
		} else if holders != nil {
			if _, err := holders.RescreenAccountHolders(ctx); err != nil {
				slog.Error("screening: the account holders were not screened again after a list refresh", "err", err)
			}
			if _, err := holders.SweepUnscreenedAccounts(ctx); err != nil {
				slog.Error("screening: the account holders never screened were not queued", "err", err)
			}
			if _, err := holders.ScreenPendingAccounts(ctx); err != nil {
				slog.Error("screening: the queued account holders were not screened", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
