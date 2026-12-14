package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/lens/internal/auth"
	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/screening"
)

// B30.149 — an account opened through POST /v1/provision under a listed name is screened and held: every change on a
// money route answers 403 ACCOUNT_UNDER_REVIEW with the one neutral sentence and nothing of the list, a payee is not
// added, looking still works, and its account reads under_review. An account opened under an unlisted name is
// unchanged. The Test screening provider holds names containing TESTSANCTION; the lists themselves are proven in
// internal/screening's B30.149 tests.
func TestB30149_AnAccountOpenedUnderAListedNameIsHeldOnEveryMoneyRoute(t *testing.T) {
	t.Parallel()
	mgr, pool := provisionManager(t)
	screener := screening.NewScreener(pool, partners.NewRegistry(nil))
	r := chi.NewRouter()
	mountProvisionRoute(r, provisionSecret, screenedSignups{mgr, screener}, nil, newKeyFixture(t).mint, nil)
	stamp := fmt.Sprint(time.Now().UnixNano())
	open := func(name string) string {
		t.Helper()
		rec, out := doProvision(t, r, provisionSecret, `{"identity":"b30149-`+name+stamp+`","display_name":"`+name+`","country":"GB"}`)
		if rec.Code != http.StatusOK || !out.Created {
			t.Fatalf("opening an account as %s = %d %s; it opens whatever the screening says", name, rec.Code, rec.Body.String())
		}
		return out.WorkspaceID
	}
	listed, unlisted := open("TESTSANCTION Trading Ltd"), open("Grace Hopper Ltd")

	store := economy.NewDualTokenStore(nil, pool, nil)
	for ws, want := range map[string]bool{listed: true, unlisted: false} {
		if got, err := store.AccountUnderReview(context.Background(), ws); err != nil || got != want {
			t.Fatalf("%s under review = %v, %v; want %v", ws, got, err, want)
		}
	}

	routes := b597MoneyRoutes(t)
	call := func(ws, method, path string) (int, map[string]any, string) {
		g := chi.NewRouter()
		g.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				next.ServeHTTP(w, req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{WorkspaceID: ws})))
			})
		})
		g.Group(func(g chi.Router) {
			g.Use(reviewGate(store))
			for _, rt := range routes {
				g.Method(rt.method, rt.pattern, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
			}
		})
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, httptest.NewRequest(method, strings.ReplaceAll(path, "{}", ws), nil))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out, rec.Body.String()
	}
	for _, m := range append([]string{"POST /v1/money/payees"}, b6152Moves...) {
		method, path, _ := strings.Cut(m, " ")
		if code, out, body := call(listed, method, path); code != http.StatusForbidden || out["code"] != accountReviewCode ||
			out["error"] != economy.AccountReviewSentence || len(out) != 2 || strings.Contains(strings.ToLower(body), "sanction") {
			t.Errorf("%s by the held account = %d %s; want 403 %s and only %q", m, code, body, accountReviewCode, economy.AccountReviewSentence)
		}
		if code, _, body := call(unlisted, method, path); code != http.StatusOK {
			t.Errorf("%s by an unheld account = %d %s; want it reached", m, code, body)
		}
	}
	for _, m := range []string{"GET /v1/money/accounts", "POST /v1/workspaces/{}/agents/pause-all"} {
		method, path, _ := strings.Cut(m, " ")
		if code, _, body := call(listed, method, path); code != http.StatusOK {
			t.Errorf("%s by the held account = %d %s; looking and stopping money stay open", m, code, body)
		}
	}

	// The account itself says so, in the same words.
	acct := chi.NewRouter()
	mountWorkspaceMoneyKindRoutes(acct, store)
	rec := httptest.NewRecorder()
	acct.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/workspaces/"+listed+"/account", nil))
	var a economy.WorkspaceAccount
	if err := json.Unmarshal(rec.Body.Bytes(), &a); rec.Code != http.StatusOK || err != nil || !a.UnderReview || a.Notice != economy.AccountReviewSentence {
		t.Fatalf("GET the held account = %d %s; want under_review and the sentence", rec.Code, rec.Body.String())
	}
	// And the economy's own refusal, written by any handler, reads as the door's.
	w := httptest.NewRecorder()
	writeJSONErr(w, http.StatusForbidden, "economy: payment refused: "+(&economy.CapabilityRefusal{Review: &economy.ReviewHold{WorkspaceID: listed}}).Error())
	if body := w.Body.String(); !strings.Contains(body, `"code":"`+accountReviewCode+`"`) || strings.Contains(body, "payment refused") {
		t.Fatalf("the economy's refusal written = %s; want the sentence and code alone", body)
	}
	// A transfer to a held account's agent is the payee side: 409, and nothing of a review.
	w = httptest.NewRecorder()
	writeTransferErr(w, economy.ErrPayeeCannotBePaid)
	if body := w.Body.String(); w.Code != http.StatusConflict || strings.Contains(body, accountReviewCode) || !strings.Contains(body, "cannot be paid just now") {
		t.Fatalf("a transfer to a held account written = %d %s; want 409 that it cannot be paid just now", w.Code, body)
	}
}
