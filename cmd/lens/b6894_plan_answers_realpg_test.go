package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

// B68.94 — the Plan page's route says how many agent answers the plan includes this month and how many are used, and the
// public plans route each plan's answers a month, so no app holds a figure.
func TestB6894_ThePlanRoutesSayTheAgentAnswersIncluded(t *testing.T) {
	t.Parallel()
	pool := agentRoutesDB(t)
	allowanceWorkspace(t, pool, "ws-6894-crew", "personal", "personal_crew")
	if _, err := pool.Exec(context.Background(), `INSERT INTO plan_allowance_uses (workspace_id, allowance, ref, currency, amount, month)
		SELECT 'ws-6894-crew', 'answer', 'atr-' || g, 'LXC', 1, date_trunc('month', now() AT TIME ZONE 'UTC')::date FROM generate_series(1, 143) g`); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Get("/v1/workspaces/{wsID}/plan", newWorkspacePlanHandler(pool))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/workspaces/ws-6894-crew/plan", nil))
	var plan struct {
		Included *int64 `json:"answers_included"`
		Used     *int64 `json:"answers_used"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &plan); w.Code != http.StatusOK || err != nil || plan.Included == nil || plan.Used == nil ||
		*plan.Included != 200 || *plan.Used != 143 {
		t.Fatalf("GET plan = %d %s (%v), want 143 of 200 agent answers used", w.Code, w.Body, err)
	}

	w = httptest.NewRecorder()
	publicPlansHandler(w, httptest.NewRequest(http.MethodGet, "/v1/public/plans", nil))
	var public struct {
		Personal, Business []struct {
			ID              string `json:"id"`
			AnswersIncluded int64  `json:"answers_included"`
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &public); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, p := range append(public.Personal, public.Business...) {
		got[p.ID] = p.AnswersIncluded
	}
	want := map[string]int64{"personal_solo": 50, "personal_crew": 200, "personal_fleet": 500, "business_studio": 500,
		"business_company": 2000, "business_group": 7400, "business_custom": 7400}
	for id, n := range want {
		if got[id] != n {
			t.Errorf("GET /v1/public/plans gives %s %d agent answers a month, want %d", id, got[id], n)
		}
	}
}
