package screening_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/talyvor/lens/internal/economy"
	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/screening"
)

// B30.154 — account holders are screened again whenever the sanctions lists change: an account opened clear is held
// once a refresh lists its exact name, and pays again once an operator releases it; a close match after a refresh opens
// one case and the account carries on; a refresh that changes nothing opens nothing; an account never screened is
// queued by the sweep.

// changingList is a list whose names are read again at each refresh, as a publisher adding an entry would serve it.
type changingList struct {
	mu      sync.Mutex
	entries []screening.Entry
}

func (l *changingList) add(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, screening.Entry{List: screening.ListOFAC, EntryID: name, Name: name, Kind: "individual"})
}

func newChangingPayments(t *testing.T) (payments, *changingList) {
	t.Helper()
	l := &changingList{}
	l.add("Banco Nacional de Cuba")
	pool := screeningPool(t)
	srv := newListServer(t)
	store := screening.NewStore(pool, []screening.Source{{List: screening.ListOFAC, URLs: []string{srv.URL + "/ofac_sdn.csv"},
		Parse: func([][]byte) ([]screening.Entry, string, error) {
			l.mu.Lock()
			defer l.mu.Unlock()
			return append([]screening.Entry(nil), l.entries...), "", nil
		}}}, screening.DefaultFuzzyThreshold, 48*time.Hour)
	return newPaymentsOn(t, pool, store), l
}

func TestB30154_AnAccountOpenedClearIsHeldWhenARefreshListsItsName(t *testing.T) {
	ctx := context.Background()
	p, list := newChangingPayments(t)
	if outcome, err := p.screener.ScreenAccountHolder(ctx, screening.AccountHolder{WorkspaceID: p.ws, Name: "Ivo Brannagh Quill"}); err != nil ||
		outcome != partners.ScreenClear {
		t.Fatalf("the sign-up name = %q, %v; want clear", outcome, err)
	}
	if run, err := p.screener.RescreenAccountHolders(ctx); err != nil || run != (screening.AccountRun{Checked: 1}) {
		t.Fatalf("the first run = %+v, %v; want the one name checked and clear", run, err)
	}

	list.add("IVO BRANNAGH QUILL")
	if err := p.store.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if run, err := p.screener.RescreenAccountHolders(ctx); err != nil || run != (screening.AccountRun{Checked: 1, Held: 1}) {
		t.Fatalf("the run after the list added the name = %+v, %v; want it held", run, err)
	}
	if c := holderCases(t, p, p.ws)["Ivo Brannagh Quill"]; c != [2]string{partners.ScreenHit, screening.CaseHeld} || !held(t, p, p.ws) {
		t.Fatalf("after the refresh: case %v, held %v; want the account held for review", c, held(t, p, p.ws))
	}
	if held(t, p, "ws-b30154-someone-else") {
		t.Fatal("a hold on one account reached another")
	}
	_, err := p.payOut("pay-rescreened", "Grace Hopper", 5_000)
	if !errors.Is(err, economy.ErrAccountUnderReview) || err.Error() != economy.AccountReviewSentence {
		t.Fatalf("the held account's payment answered %v; want only %q", err, economy.AccountReviewSentence)
	}
	if e, ps := p.posted(t, "pay-rescreened"); e != 0 || ps != 0 || p.companyPence(t) != 50_000 {
		t.Fatalf("the held account's payment wrote %d entries and %d postings, the company holds %d", e, ps, p.companyPence(t))
	}

	var caseID string
	if err := p.pool.QueryRow(ctx, `SELECT id FROM compliance_cases WHERE workspace_id = $1 AND subject_kind = 'account'`, p.ws).Scan(&caseID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.screener.Decide(ctx, caseID, true, "operator:b30154", "not them: a different date of birth"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.payOut("pay-rescreened", "Grace Hopper", 5_000); err != nil {
		t.Fatalf("the released account's payment: %v", err)
	}
	if e, ps := p.posted(t, "pay-rescreened"); e != 1 || ps != 2 || p.companyPence(t) != 45_000 {
		t.Fatalf("the released account's payment wrote %d entries and %d postings, the company holds %d", e, ps, p.companyPence(t))
	}
}

func TestB30154_ACloseMatchAfterARefreshOpensOneCaseAndARefreshWithNoChangeOpensNone(t *testing.T) {
	ctx := context.Background()
	p, list := newChangingPayments(t)
	if outcome, err := p.screener.ScreenAccountHolder(ctx, screening.AccountHolder{WorkspaceID: p.ws, Name: "Petronella Vashti Okafor", Country: "GB"}); err != nil ||
		outcome != partners.ScreenClear {
		t.Fatalf("the sign-up name = %q, %v; want clear", outcome, err)
	}
	list.add("PETRONELA VASHTI OKAFOR")
	if err := p.store.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if run, err := p.screener.RescreenAccountHolders(ctx); err != nil || run != (screening.AccountRun{Checked: 1, Flagged: 1}) {
		t.Fatalf("the run after the list added a close name = %+v, %v; want it flagged", run, err)
	}
	if cs := holderCases(t, p, p.ws); len(cs) != 1 || cs["Petronella Vashti Okafor"] != [2]string{partners.ScreenReview, screening.CaseHeld} || held(t, p, p.ws) {
		t.Fatalf("after the refresh: cases %v, held %v; want one case for review and the account carrying on", cs, held(t, p, p.ws))
	}
	if _, err := p.payOut("pay-flagged", "Grace Hopper", 5_000); err != nil {
		t.Fatalf("the flagged account's payment: %v", err)
	}
	if e, ps := p.posted(t, "pay-flagged"); e != 1 || ps != 2 {
		t.Fatalf("the flagged account's payment wrote %d entries and %d postings", e, ps)
	}

	// The lists unchanged: no new run until a refresh, and a refresh that changes nothing opens nothing.
	if run, err := p.screener.RescreenAccountHolders(ctx); err != nil || run != (screening.AccountRun{}) {
		t.Fatalf("a run with no refresh = %+v, %v; want nothing screened", run, err)
	}
	if err := p.store.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if run, err := p.screener.RescreenAccountHolders(ctx); err != nil || run != (screening.AccountRun{Checked: 1, Flagged: 1}) {
		t.Fatalf("the run after a refresh with no change = %+v, %v", run, err)
	}
	var cases int
	if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM compliance_cases WHERE workspace_id = $1`, p.ws).Scan(&cases); err != nil || cases != 1 {
		t.Fatalf("%d cases after a refresh with no change, %v; want the one", cases, err)
	}
}

func TestB30154_AReleasedCloseMatchIsHeldWhenARefreshListsTheNameExactly(t *testing.T) {
	ctx := context.Background()
	p, list := newChangingPayments(t)
	list.add("PETRONELA VASHTI OKAFOR")
	if err := p.store.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if outcome, err := p.screener.ScreenAccountHolder(ctx, screening.AccountHolder{WorkspaceID: p.ws, Name: "Petronella Vashti Okafor"}); err != nil ||
		outcome != partners.ScreenReview {
		t.Fatalf("the sign-up name = %q, %v; want review", outcome, err)
	}
	var caseID string
	if err := p.pool.QueryRow(ctx, `SELECT id FROM compliance_cases WHERE workspace_id = $1 AND subject_kind = 'account'`, p.ws).Scan(&caseID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.screener.Decide(ctx, caseID, true, "operator:b30154", "not them: a different spelling and country"); err != nil {
		t.Fatal(err)
	}

	list.add("PETRONELLA VASHTI OKAFOR")
	if err := p.store.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if run, err := p.screener.RescreenAccountHolders(ctx); err != nil || run != (screening.AccountRun{Checked: 1, Held: 1}) {
		t.Fatalf("the run after the list added the exact name = %+v, %v; want it held", run, err)
	}
	if cs := holderCases(t, p, p.ws); len(cs) != 1 || cs["Petronella Vashti Okafor"] != [2]string{partners.ScreenHit, screening.CaseHeld} || !held(t, p, p.ws) {
		t.Fatalf("after the refresh: cases %v, held %v; want the one case an exact match, held", cs, held(t, p, p.ws))
	}
	if _, err := p.payOut("pay-escalated", "Grace Hopper", 5_000); !errors.Is(err, economy.ErrAccountUnderReview) {
		t.Fatalf("the held account's payment answered %v", err)
	}
	if e, ps := p.posted(t, "pay-escalated"); e != 0 || ps != 0 {
		t.Fatalf("the held account's payment wrote %d entries and %d postings", e, ps)
	}
	var audited int
	if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM operator_audit WHERE action = 'compliance.case.escalate' AND target = $1`,
		screening.AuditTarget(caseID)).Scan(&audited); err != nil || audited != 1 {
		t.Fatalf("%d escalations in the operator audit trail, %v; want 1", audited, err)
	}
}

func TestB30154_AnAccountNeverScreenedIsQueuedByTheSweep(t *testing.T) {
	ctx := context.Background()
	p, _ := newChangingPayments(t)
	// Opened when its screening and its queueing both failed: a workspace, and no record of it anywhere.
	for id, name := range map[string]string{"ws-b30154-lost": "Banco Nacional de Cuba", "ws-b30154-screened": "Ada Lovelace"} {
		if _, err := p.pool.Exec(ctx, `INSERT INTO workspaces (id, name, cache_prefix) VALUES ($1, $2, $1)`, id, name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.screener.ScreenAccountHolder(ctx, screening.AccountHolder{WorkspaceID: "ws-b30154-screened", Name: "Ada Lovelace"}); err != nil {
		t.Fatal(err)
	}
	// A company whose check passed, and whose saved director is listed.
	for _, q := range []string{
		`INSERT INTO workspace_business_details (workspace_id, company_name, updated_by) VALUES ('ws-b30154-screened', 'Ada Lovelace', 'owner')`,
		`INSERT INTO workspace_business_people (workspace_id, position, name, role) VALUES ('ws-b30154-screened', 0, 'Banco Nacional de Cuba', 'director')`,
		`INSERT INTO workspace_verifications (workspace_id, level, subject, method, status, evidence_ref, verified_name)
			VALUES ('ws-b30154-screened', 3, 'company', 'test', 'completed', 'ev-b30154', 'Ada Lovelace')`,
	} {
		if _, err := p.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := p.screener.SweepUnscreenedAccounts(ctx); err != nil || n != 2 {
		t.Fatalf("the sweep queued %d, %v; want the account never screened and the director", n, err)
	}
	queued := map[string]bool{}
	rows, err := p.pool.Query(ctx, `SELECT workspace_id || '/' || name FROM account_screenings_pending`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var q string
		if err := rows.Scan(&q); err != nil {
			t.Fatal(err)
		}
		queued[q] = true
	}
	if !queued["ws-b30154-lost/Banco Nacional de Cuba"] || !queued["ws-b30154-screened/Banco Nacional de Cuba"] {
		t.Fatalf("queued %v", queued)
	}
	if n, err := p.screener.SweepUnscreenedAccounts(ctx); err != nil || n != 0 {
		t.Fatalf("a second sweep queued %d, %v; want none, it is queued already", n, err)
	}
	if run, err := p.screener.ScreenPendingAccounts(ctx); err != nil || run != (screening.AccountRun{Checked: 2, Held: 2}) {
		t.Fatalf("the queued names' run = %+v, %v; want both screened and held", run, err)
	}
	if !held(t, p, "ws-b30154-lost") || !held(t, p, "ws-b30154-screened") || held(t, p, p.ws) {
		t.Fatal("the sweep's run held the wrong accounts")
	}
	if n, err := p.screener.SweepUnscreenedAccounts(ctx); err != nil || n != 0 {
		t.Fatalf("a sweep after the run queued %d, %v; want none", n, err)
	}
}
