package screening_test

import (
	"context"
	"errors"
	"testing"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/screening"
)

// B30.149 — every account holder is screened against the fixture lists, at sign-up and again at the identity check:
// an exact match holds the account (its case open, its payments refused with the neutral sentence and nothing posted)
// until an operator releases it; a close match opens a case and the account pays on; an unlisted name is neither.

// holderCases is the cases about ws's holders: name → outcome and status.
func holderCases(t *testing.T, p payments, ws string) map[string][2]string {
	t.Helper()
	rows, err := p.pool.Query(context.Background(), `SELECT name, outcome, status FROM compliance_cases
		WHERE workspace_id = $1 AND subject_kind = 'account' AND subject_id = $1`, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][2]string{}
	for rows.Next() {
		var name, outcome, status string
		if err := rows.Scan(&name, &outcome, &status); err != nil {
			t.Fatal(err)
		}
		out[name] = [2]string{outcome, status}
	}
	return out
}

func held(t *testing.T, p payments, ws string) bool {
	t.Helper()
	h, err := screening.AccountHeld(context.Background(), p.pool, ws)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestB30149_AnAccountOpenedAsAListedNameIsHeldAndPaysNothingUntilReleased(t *testing.T) {
	ctx := context.Background()
	p := newPayments(t)
	outcome, err := p.screener.ScreenAccountHolder(ctx, screening.AccountHolder{WorkspaceID: p.ws, Name: "Muhammad Taher Anwari"})
	if err != nil || outcome != partners.ScreenHit {
		t.Fatalf("screening a listed name at sign-up = %q, %v; want a hit", outcome, err)
	}
	c, ok := holderCases(t, p, p.ws)["Muhammad Taher Anwari"]
	if !ok || c != [2]string{partners.ScreenHit, screening.CaseHeld} || !held(t, p, p.ws) {
		t.Fatalf("the account's case = %v (found %v), held %v; want an exact match held for review", c, ok, held(t, p, p.ws))
	}
	if held(t, p, "ws-b30149-someone-else") {
		t.Fatal("a hold on one account reached another")
	}

	_, err = p.payOut("pay-held", "Grace Hopper", 5_000)
	if !errors.Is(err, economy.ErrAccountUnderReview) || err.Error() != economy.AccountReviewSentence {
		t.Fatalf("a held account's payment answered %v; want only %q", err, economy.AccountReviewSentence)
	}
	if e, ps := p.posted(t, "pay-held"); e != 0 || ps != 0 || p.companyPence(t) != 50_000 {
		t.Fatalf("a held account's payment wrote %d entries and %d postings, the company holds %d", e, ps, p.companyPence(t))
	}

	var caseID string
	if err := p.pool.QueryRow(ctx, `SELECT id FROM compliance_cases WHERE workspace_id = $1 AND subject_kind = 'account'`, p.ws).Scan(&caseID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.screener.Decide(ctx, caseID, true, "operator:b30149", "not them: a different date of birth"); err != nil {
		t.Fatal(err)
	}
	if held(t, p, p.ws) {
		t.Fatal("the account is still held after the operator released its case")
	}
	if _, err := p.payOut("pay-held", "Grace Hopper", 5_000); err != nil {
		t.Fatalf("a released account's payment: %v", err)
	}
	if e, ps := p.posted(t, "pay-held"); e != 1 || ps != 2 || p.companyPence(t) != 45_000 {
		t.Fatalf("a released account's payment wrote %d entries and %d postings, the company holds %d", e, ps, p.companyPence(t))
	}
}

func TestB30149_ACloseMatchIsFlaggedAndPaysAndAnUnlistedNameIsNeither(t *testing.T) {
	ctx := context.Background()
	p := newPayments(t)
	if outcome, err := p.screener.ScreenAccountHolder(ctx, screening.AccountHolder{WorkspaceID: p.ws, Name: "Mohamad Taher Anwari"}); err != nil ||
		outcome != partners.ScreenReview {
		t.Fatalf("a close variant = %q, %v; want review", outcome, err)
	}
	if c := holderCases(t, p, p.ws)["Mohamad Taher Anwari"]; c != [2]string{partners.ScreenReview, screening.CaseHeld} || held(t, p, p.ws) {
		t.Fatalf("a close match's case = %v, account held %v; want a case for review and the account carrying on", c, held(t, p, p.ws))
	}
	if outcome, err := p.screener.ScreenAccountHolder(ctx, screening.AccountHolder{WorkspaceID: p.ws, Name: "Ada Lovelace"}); err != nil ||
		outcome != partners.ScreenClear {
		t.Fatalf("an unlisted name = %q, %v; want clear", outcome, err)
	}
	if cs := holderCases(t, p, p.ws); len(cs) != 1 {
		t.Fatalf("cases after a close and an unlisted name: %v; want the close one alone", cs)
	}
	if _, err := p.payOut("pay-flagged", "Grace Hopper", 5_000); err != nil {
		t.Fatalf("a flagged account's payment: %v", err)
	}
	if e, ps := p.posted(t, "pay-flagged"); e != 1 || ps != 2 {
		t.Fatalf("a flagged account's payment wrote %d entries and %d postings", e, ps)
	}
}

func TestB30149_TheIdentityCheckScreensAgainAndADirectorHoldsTheBusiness(t *testing.T) {
	ctx := context.Background()
	p := newPayments(t)
	p.money.SetAccountHolderScreener(p.screener)
	kyc := partners.OneVerifier(&partners.TestKYCProvider{})
	if outcome, _ := p.screener.ScreenAccountHolder(ctx, screening.AccountHolder{WorkspaceID: p.ws, Name: "Acme Ltd"}); outcome != partners.ScreenClear {
		t.Fatalf("the sign-up name = %q, want clear", outcome)
	}
	// A person verified under a listed name, though the account opened under another.
	if _, err := p.money.StartVerification(ctx, kyc, p.ws, "owner", economy.VerificationRequest{Level: economy.LevelIdentity,
		Name: "Muhammad Taher Anwari", Country: "GB", DateOfBirth: "1961-01-01"}); err != nil {
		t.Fatal(err)
	}
	if c := holderCases(t, p, p.ws)["Muhammad Taher Anwari"]; c[0] != partners.ScreenHit || !held(t, p, p.ws) {
		t.Fatalf("after the identity check: case %v, held %v; want the account held", c, held(t, p, p.ws))
	}
	if _, err := p.payOut("pay-verified", "Grace Hopper", 1_000); !errors.Is(err, economy.ErrAccountUnderReview) {
		t.Fatalf("the held account's payment answered %v", err)
	}

	// Another account: the person is clear, the company is clear, a director is listed.
	const biz = "ws-b30149-biz"
	if _, err := p.money.StartVerification(ctx, kyc, biz, "owner", economy.VerificationRequest{Level: economy.LevelContact,
		Email: "ada@example.com", Phone: "+447700900123"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.money.StartVerification(ctx, kyc, biz, "owner", economy.VerificationRequest{Level: economy.LevelIdentity,
		Name: "Ada Lovelace", Country: "GB", DateOfBirth: "1990-12-10"}); err != nil {
		t.Fatal(err)
	}
	if held(t, p, biz) {
		t.Fatal("an unlisted person held their account")
	}
	if _, err := p.money.StartVerification(ctx, kyc, biz, "owner", economy.VerificationRequest{Level: economy.LevelCompany,
		Name: "Lovelace Engines Ltd", Country: "GB", CompanyNumber: "01234567", Directors: []string{"Ada Lovelace"},
		SignificantControl: []string{"Ada Lovelace", "Banco Nacional de Cuba"}}); err != nil {
		t.Fatal(err)
	}
	cs := holderCases(t, p, biz)
	if c := cs["Banco Nacional de Cuba"]; c[0] != partners.ScreenHit || len(cs) != 1 || !held(t, p, biz) {
		t.Fatalf("after the company check: cases %v, held %v; want the controller's exact match to hold the business", cs, held(t, p, biz))
	}
	if _, ok := holderCases(t, p, p.ws)["Banco Nacional de Cuba"]; ok {
		t.Fatal("the business's case reached another account")
	}
}

func TestB30149_StaleListsQueueTheHolderAndTheBackfillRunCounts(t *testing.T) {
	ctx := context.Background()
	p := newPayments(t)
	// Every account there was is queued by the migration; three are queued here as it queues them.
	for ws, name := range map[string]string{"ws-b30149-a": "Banco Nacional de Cuba", "ws-b30149-b": "Mohamad Taher Anwari", "ws-b30149-c": "Ada Lovelace"} {
		if _, err := p.pool.Exec(ctx, `INSERT INTO account_screenings_pending (workspace_id, name) VALUES ($1, $2)`, ws, name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.pool.Exec(ctx, `UPDATE screening_lists SET loaded_at = now() - interval '49 hours' WHERE list = 'UK'`); err != nil {
		t.Fatal(err)
	}
	// Opening an account on stale lists carries on, and the name waits for fresh ones.
	if _, err := p.screener.ScreenAccountHolder(ctx, screening.AccountHolder{WorkspaceID: "ws-b30149-d", Name: "Muhammad Taher Anwari"}); err != nil {
		t.Fatal(err)
	}
	if run, err := p.screener.ScreenPendingAccounts(ctx); err != nil || run != (screening.AccountRun{}) {
		t.Fatalf("a run on stale lists = %+v, %v; want nothing screened", run, err)
	}
	var queued int
	if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM account_screenings_pending`).Scan(&queued); err != nil || queued != 4 {
		t.Fatalf("%d queued, %v; want 4", queued, err)
	}
	if err := p.store.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	run, err := p.screener.ScreenPendingAccounts(ctx)
	if err != nil || run != (screening.AccountRun{Checked: 4, Held: 2, Flagged: 1}) {
		t.Fatalf("the run on fresh lists = %+v, %v; want 4 checked, 2 held, 1 flagged", run, err)
	}
	if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM account_screenings_pending`).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("%d still queued, %v", queued, err)
	}
	if !held(t, p, "ws-b30149-a") || held(t, p, "ws-b30149-b") || held(t, p, "ws-b30149-c") || !held(t, p, "ws-b30149-d") {
		t.Fatal("the run held the wrong accounts")
	}
}

// B30.153 — DONE: the identity check's date of birth and country rank or clear a close match on the holder: verified
// as "Muhammad Taher Anwary", born 1975 and of GB, no case opens against AFG0009 (born 1961, of Afghanistan); born
// 1961 the case opens for review and says the date of birth agrees.
func TestB30153_TheIdentityCheckClearsACloseMatchBornOtherwiseAndOfAnotherCountry(t *testing.T) {
	ctx := context.Background()
	p := newPayments(t)
	for ws, born := range map[string]string{"ws-b30153-1975": "1975-04-02", "ws-b30153-1961": "1961-04-02"} {
		if _, err := p.screener.ScreenAccountHolder(ctx, screening.AccountHolder{WorkspaceID: ws, Name: "Muhammad Taher Anwary",
			DateOfBirth: born, Country: "GB"}); err != nil {
			t.Fatal(err)
		}
	}
	if cs := holderCases(t, p, "ws-b30153-1975"); len(cs) != 0 {
		t.Fatalf("born 1975, of GB: cases %v; want none", cs)
	}
	c, err := p.screener.Cases(ctx, screening.CaseHeld, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range c {
		if k.WorkspaceID == "ws-b30153-1961" {
			if k.Outcome != partners.ScreenReview || len(k.Matches) == 0 || k.Matches[0].DateOfBirth != screening.Agrees {
				t.Fatalf("born 1961: %+v; want held for review, the date of birth agreeing", k)
			}
			return
		}
	}
	t.Fatalf("born 1961, of GB: no held case; want one for review")
}
