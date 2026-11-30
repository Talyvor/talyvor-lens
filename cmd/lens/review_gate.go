package main

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/screening"
	"github.com/talyvor/lens/internal/workspace"
)

// review_gate.go — B30.149: AN ACCOUNT HELD FOR REVIEW CAN SIGN IN AND READ, AND MOVES NO MONEY.
//
// Its holder's name matched a sanctions list exactly when the account opened or at its identity or company check
// (screening.ScreenAccountHolder), and until an operator releases the case every money route (moneyRoutes) that
// changes something is refused to it: 403, code ACCOUNT_UNDER_REVIEW, and one neutral sentence
// (economy.AccountReviewSentence) — never the list, the match or the word for either. The changes open are the identity
// gate's (identityOpenRoutes: controls that stop money, refusals, rules, sign-in, quotes), less saving or confirming a
// payee: a held account adds none. The workspace judged is the path's {wsID}, else the caller's; the operator passes.
// A failed read answers 500: it fails closed. Behind the door every money capability asks the same (economy
// freezeRefusal), for money that does not come through a route: the connector's tools, schedules and approvals.

// reviewReader is what reviewGate asks; *economy.DualTokenStore answers it.
type reviewReader interface {
	AccountUnderReview(ctx context.Context, workspaceID string) (bool, error)
}

// accountReviewCode is the code the apps read on the refusal, to grey out money actions with the sentence.
const accountReviewCode = "ACCOUNT_UNDER_REVIEW"

// reviewOpenRoutes is identityOpenRoutes without the payee routes.
var reviewOpenRoutes = func() map[string]string {
	out := map[string]string{}
	for route, why := range identityOpenRoutes {
		if !strings.Contains(route, " /v1/money/payees") {
			out[route] = why
		}
	}
	return out
}()

// reviewGate refuses every change on a money route not named in reviewOpenRoutes to an account held for review.
func reviewGate(reviews reviewReader) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			pattern := blankRouteParams(chi.RouteContext(req.Context()).RoutePattern())
			_, money := moneyRoutes[pattern]
			_, open := reviewOpenRoutes[req.Method+" "+pattern]
			if !money || open || req.Method == http.MethodGet || req.Method == http.MethodHead || req.Method == http.MethodOptions {
				next.ServeHTTP(w, req)
				return
			}
			caller, admin := callerWorkspaceID(req.Context())
			ws := chi.URLParam(req, "wsID")
			if ws == "" {
				ws = caller
			}
			if admin || ws == "" {
				next.ServeHTTP(w, req)
				return
			}
			held, err := reviews.AccountUnderReview(req.Context(), ws)
			if err != nil {
				writeJSONErr(w, http.StatusInternalServerError, "could not read whether the account is held for review")
				return
			}
			if held {
				writeJSONOK(w, http.StatusForbidden, map[string]string{"error": economy.AccountReviewSentence, "code": accountReviewCode})
				return
			}
			next.ServeHTTP(w, req)
		})
	}
}

// accountHolderScreener is *screening.Screener.
type accountHolderScreener interface {
	ScreenAccountHolder(ctx context.Context, h screening.AccountHolder) (string, error)
}

// screenedSignups is the workspace manager POST /v1/provision opens accounts through, each screened by the name it is
// opened with once it is registered (B30.149). Opening never waits on the lists: a screening that cannot run now is
// queued by the screener, and nothing it answers stops the account opening.
type screenedSignups struct {
	*workspace.Manager
	screen accountHolderScreener
}

// RegisterWorkspace registers ws, then screens its name.
func (s screenedSignups) RegisterWorkspace(ctx context.Context, ws workspace.Workspace, opts ...workspace.RegisterOption) error {
	if err := s.Manager.RegisterWorkspace(ctx, ws, opts...); err != nil {
		return err
	}
	if s.screen != nil {
		if _, err := s.screen.ScreenAccountHolder(ctx, screening.AccountHolder{WorkspaceID: ws.ID, Name: ws.Name}); err != nil {
			slog.Error("provision: a new account's name was neither screened nor queued", "workspace", ws.ID, "err", err)
		}
	}
	return nil
}
