package screening

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/operatoraudit"
	"github.com/talyvor/lens/internal/partners"
)

// accounts.go — B30.149: EVERY ACCOUNT HOLDER IS SCREENED, at sign-up by the name the account is opened with, and again
// at the identity or company check by the name it is asked for — with the person's date of birth and country, and a
// company's directors and people with significant control, each by name. The matcher is the one payees go through
// (Store.Match, through the screening provider): an exact match holds the account, a close one only flags it.
//
// A match opens a compliance case about the account: subject_kind account, subject_id the workspace, one per name.
// Every such case is held, for the same operator queue and Decide as a payee's. An exact match (outcome hit) also holds
// the account until the operator releases its case: it can sign in and read, and moves no money (AccountHeld, asked
// by every money capability and every money route). A refused case — the operator found it is them — holds the account
// for good. A close match (outcome review) is for the operator to look at; the account carries on.
//
// Lists out of date or unreadable never stop an account opening: the name is queued (account_screenings_pending) and
// screened as soon as the lists are fresh again (ScreenPendingAccounts) — screened at once as well when the lists can
// be read, so an old listing still holds it.

// SubjectAccount is a case about an account holder: its subject_id is the workspace.
const SubjectAccount = "account"

// AccountHolder is a name an account is held by: the person or company it was opened for, or a director or person
// with significant control of that company.
type AccountHolder struct {
	WorkspaceID string
	Name        string
	DateOfBirth string // a person's, YYYY-MM-DD, when the check was given one: to tell people apart
	Country     string // ISO 3166-1 alpha-2, when known
}

// accountCapability is the capability an account holder is screened for: the money an account moves out first.
const accountCapability = "payments_out"

// ScreenAccountHolder screens h and answers the outcome: partners.ScreenHit (the account is held), ScreenReview (a case
// is open, the account carries on) or ScreenClear. A name screened before for the account reads its case. While the
// lists are out of date or unreadable the name is queued to be screened again once they are fresh; an error is
// returned only when it could be neither screened nor queued.
func (s *Screener) ScreenAccountHolder(ctx context.Context, h AccountHolder) (string, error) {
	h.Name = strings.TrimSpace(h.Name)
	if h.WorkspaceID == "" || h.Name == "" || h.Name == h.WorkspaceID {
		return partners.ScreenClear, nil
	}
	if s.lists != nil {
		if _, stale, err := s.lists.ListsAge(ctx); err != nil || stale {
			if err := s.queueAccountHolder(ctx, h); err != nil {
				return "", err
			}
		}
	}
	outcome, err := s.screenAccountHolder(ctx, h)
	if err != nil {
		if qerr := s.queueAccountHolder(ctx, h); qerr != nil {
			return "", errors.Join(err, qerr)
		}
		slog.Warn("screening: an account holder could not be screened now and is queued", "workspace", h.WorkspaceID, "err", err)
		return partners.ScreenClear, nil
	}
	return outcome, nil
}

func (s *Screener) queueAccountHolder(ctx context.Context, h AccountHolder) error {
	if _, err := s.pool.Exec(ctx, `INSERT INTO account_screenings_pending (workspace_id, name, country) VALUES ($1, $2, $3)
		ON CONFLICT (workspace_id, name) DO NOTHING`, h.WorkspaceID, h.Name, strings.ToUpper(strings.TrimSpace(h.Country))); err != nil {
		return fmt.Errorf("screening: queue an account holder: %w", err)
	}
	return nil
}

// screenAccountHolder screens h now, opening its case on a match, and records that h was screened (B30.154).
func (s *Screener) screenAccountHolder(ctx context.Context, h AccountHolder) (string, error) {
	outcome, err := s.screenHolderName(ctx, h)
	if err != nil {
		return "", err
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO account_holder_screenings (workspace_id, name, country) VALUES ($1, $2, $3)
		ON CONFLICT (workspace_id, name) DO UPDATE SET screened_at = now(),
			country = CASE WHEN EXCLUDED.country <> '' THEN EXCLUDED.country ELSE account_holder_screenings.country END`,
		h.WorkspaceID, h.Name, strings.ToUpper(strings.TrimSpace(h.Country))); err != nil {
		return "", fmt.Errorf("screening: record an account holder screened: %w", err)
	}
	return outcome, nil
}

func (s *Screener) screenHolderName(ctx context.Context, h AccountHolder) (string, error) {
	c := Case{WorkspaceID: h.WorkspaceID, SubjectKind: SubjectAccount, SubjectID: h.WorkspaceID, Name: h.Name}
	prior, err := s.caseFor(ctx, c)
	switch {
	case err == nil && prior.Outcome != partners.ScreenReview:
		return prior.Outcome, nil
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return "", err
	}
	prov, err := s.providers.Screening(ctx, accountCapability)
	if err != nil {
		return "", err
	}
	res, err := prov.ScreenName(partners.WithWorkspace(ctx, h.WorkspaceID),
		partners.NameScreen{Name: h.Name, DateOfBirth: h.DateOfBirth, Country: strings.ToUpper(strings.TrimSpace(h.Country))})
	if err != nil {
		return "", err
	}
	if prior.ID != "" {
		// A close match before (B30.154): the lists now listing the name exactly hold the account, even where an operator
		// released the close one; anything else leaves the case as it is.
		if res.Outcome != partners.ScreenHit {
			return prior.Outcome, nil
		}
		return s.escalateHolderCase(ctx, prior, res.Matches)
	}
	switch res.Outcome {
	case partners.ScreenClear:
		return partners.ScreenClear, nil
	case partners.ScreenHit, partners.ScreenReview:
		c.Outcome, c.Status = res.Outcome, CaseHeld
	default:
		return "", fmt.Errorf("the provider answered %q", res.Outcome)
	}
	matches, err := json.Marshal(res.Matches)
	if err != nil {
		return "", err
	}
	c.ID, c.Kind, c.Provider = "cc_"+uuid.NewString(), "screening", prov.Name()
	if _, err := s.pool.Exec(ctx, `INSERT INTO compliance_cases (id, workspace_id, kind, subject_kind, subject_id, name, outcome, status,
			matches, provider, capability)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (workspace_id, subject_kind, subject_id, name, direction, currency) WHERE kind = 'screening' DO NOTHING`,
		c.ID, c.WorkspaceID, c.Kind, c.SubjectKind, c.SubjectID, c.Name, c.Outcome, c.Status, string(matches), c.Provider,
		accountCapability); err != nil {
		return "", fmt.Errorf("open the compliance case: %w", err)
	}
	// Two screenings at once open one case: whichever was first is the account's.
	opened, err := s.caseFor(ctx, c)
	if err != nil {
		return "", err
	}
	return opened.Outcome, nil
}

// escalateHolderCase makes c, a close match about an account holder, the exact match the lists now answer: held for an
// operator again, the account with it, and the step in the operator audit trail. A case an operator refused stays so.
func (s *Screener) escalateHolderCase(ctx context.Context, c Case, found []partners.ScreeningMatch) (string, error) {
	matches, err := json.Marshal(found)
	if err != nil {
		return "", err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE compliance_cases SET outcome = 'hit', status = 'held', matches = $2
		WHERE id = $1 AND outcome = 'review' AND status <> 'refused'`, c.ID, string(matches))
	if err != nil {
		return "", fmt.Errorf("screening: hold an account holder's case: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return c.Outcome, nil
	}
	if _, err := operatoraudit.RecordIn(ctx, tx, operatoraudit.Entry{Actor: "lens:screening", Action: "compliance.case.escalate",
		Target: AuditTarget(c.ID), Detail: "a list refresh matched the name exactly; held for review again"}); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return partners.ScreenHit, nil
}

// AccountHeldSQL answers whether workspace $1 is held for review: a case about its holder that matched exactly and is
// not yet released, or any case about its holder an operator refused.
const AccountHeldSQL = `SELECT EXISTS (SELECT 1 FROM compliance_cases WHERE workspace_id = $1 AND subject_kind = 'account'
	AND subject_id = $1 AND kind = 'screening' AND ((outcome = 'hit' AND status = 'held') OR status = 'refused'))`

// AccountHeld says whether workspaceID is held for review (AccountHeldSQL).
func AccountHeld(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, workspaceID string) (bool, error) {
	var held bool
	if err := q.QueryRow(ctx, AccountHeldSQL, workspaceID).Scan(&held); err != nil {
		return false, fmt.Errorf("screening: account held: %w", err)
	}
	return held, nil
}

// AccountRun is what one run over account holders did: how many names were checked, how many held their account, how
// many were flagged for review, and how many could not be screened now and wait in the queue. Counts only: never a name.
type AccountRun struct {
	Checked int `json:"checked"`
	Held    int `json:"held"`
	Flagged int `json:"flagged"`
	Skipped int `json:"skipped"`
}

func (r *AccountRun) count(outcome string) {
	r.Checked++
	switch outcome {
	case partners.ScreenHit:
		r.Held++
	case partners.ScreenReview:
		r.Flagged++
	}
}

// ScreenPendingAccounts screens every queued account holder once the lists are fresh — every account that existed when
// B30.149 shipped is queued by its migration, so its first run is that backfill — and logs the counts. While the lists
// are out of date it screens nothing and the queue waits. A name that cannot be screened stays queued.
func (s *Screener) ScreenPendingAccounts(ctx context.Context) (AccountRun, error) {
	var run AccountRun
	if s.lists != nil {
		if _, stale, err := s.lists.ListsAge(ctx); err != nil || stale {
			return run, err
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT workspace_id, name, country FROM account_screenings_pending ORDER BY queued_at, workspace_id, name`)
	if err != nil {
		return run, fmt.Errorf("screening: queued account holders: %w", err)
	}
	queued, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (AccountHolder, error) {
		var h AccountHolder
		return h, row.Scan(&h.WorkspaceID, &h.Name, &h.Country)
	})
	if err != nil {
		return run, fmt.Errorf("screening: queued account holders: %w", err)
	}
	for _, h := range queued {
		outcome, err := s.screenAccountHolder(ctx, h)
		if err != nil {
			slog.Warn("screening: a queued account holder could not be screened; it stays queued", "workspace", h.WorkspaceID, "err", err)
			run.Skipped++
			continue
		}
		if _, err := s.pool.Exec(ctx, `DELETE FROM account_screenings_pending WHERE workspace_id = $1 AND name = $2`, h.WorkspaceID, h.Name); err != nil {
			return run, fmt.Errorf("screening: queued account holders: %w", err)
		}
		run.count(outcome)
	}
	if run.Checked > 0 || run.Skipped > 0 {
		slog.Info("screening: queued account holders screened", "checked", run.Checked, "held", run.Held, "flagged", run.Flagged,
			"skipped", run.Skipped)
	}
	return run, nil
}

// SweepUnscreenedAccounts queues every account holder's name that has no record of being screened, no case and no row
// in the queue — the name an account opened with, each name a passed identity or company check verified, and a checked
// company's saved name, directors and people with significant control (what its check is handed) — so an
// account whose screening and queueing both failed when it opened is screened on the next run (B30.154). It answers
// how many names it queued.
func (s *Screener) SweepUnscreenedAccounts(ctx context.Context) (int, error) {
	tag, err := s.pool.Exec(ctx, `INSERT INTO account_screenings_pending (workspace_id, name, country)
		SELECT h.workspace_id, h.name, h.country FROM (
			SELECT id AS workspace_id, btrim(name) AS name, '' AS country FROM workspaces WHERE btrim(name) <> '' AND btrim(name) <> id
			UNION ALL
			(SELECT DISTINCT ON (workspace_id, btrim(verified_name)) workspace_id, btrim(verified_name), country
			FROM workspace_verifications WHERE level IN (2, 3) AND status = 'completed' AND btrim(verified_name) <> ''
			ORDER BY workspace_id, btrim(verified_name), created_at DESC)
			UNION ALL
			SELECT d.workspace_id, btrim(n.name), '' FROM workspace_business_details d
			CROSS JOIN LATERAL (SELECT d.company_name AS name UNION ALL SELECT p.name FROM workspace_business_people p
				WHERE p.workspace_id = d.workspace_id) n
			WHERE btrim(n.name) <> '' AND EXISTS (SELECT 1 FROM workspace_verifications v WHERE v.workspace_id = d.workspace_id
				AND v.level = 3 AND v.status = 'completed')
		) h
		WHERE NOT EXISTS (SELECT 1 FROM account_holder_screenings r WHERE r.workspace_id = h.workspace_id AND r.name = h.name)
		  AND NOT EXISTS (SELECT 1 FROM compliance_cases c WHERE c.workspace_id = h.workspace_id AND c.subject_kind = 'account'
				AND c.subject_id = h.workspace_id AND c.kind = 'screening' AND c.name = h.name)
		ON CONFLICT (workspace_id, name) DO NOTHING`)
	if err != nil {
		return 0, fmt.Errorf("screening: sweep unscreened account holders: %w", err)
	}
	if n := int(tag.RowsAffected()); n > 0 {
		slog.Info("screening: account holders with no screening queued", "queued", n)
		return n, nil
	}
	return 0, nil
}

// rescreenBatch is how many account holders one query reads when they are all screened again.
const rescreenBatch = 500

// listVersions is the version of each list in force, list:version joined by commas: a refresh that succeeds moves it.
func (s *Screener) listVersions(ctx context.Context) (string, error) {
	var lists []string
	if s.lists != nil {
		for _, src := range s.lists.sources {
			lists = append(lists, src.List)
		}
	}
	var v string
	err := s.pool.QueryRow(ctx, `SELECT coalesce(string_agg(list || ':' || version, ',' ORDER BY list), '') FROM screening_lists
		WHERE loaded_at IS NOT NULL AND (cardinality($1::text[]) = 0 OR list = ANY($1))`, lists).Scan(&v)
	if err != nil {
		return "", fmt.Errorf("screening: the lists' versions: %w", err)
	}
	return v, nil
}

// RescreenAccountHolders screens every account holder's name again once a list refresh has moved the lists in force
// (B30.154): each name screened before, with its country, through the same matcher and cases as when the account
// opened — an exact match holds the account, a close one opens a case for review, and a name already in a case reads
// its case, so a refresh that changed nothing opens nothing. The lists publish no change set, so every name is screened
// again, in batches, off the request path (the leader's list refresh). It does nothing while the lists are out of date
// or have not moved since the last run. A name that cannot be screened now is queued (ScreenPendingAccounts).
func (s *Screener) RescreenAccountHolders(ctx context.Context) (AccountRun, error) {
	var run AccountRun
	if s.lists != nil {
		if _, stale, err := s.lists.ListsAge(ctx); err != nil || stale {
			return run, err
		}
	}
	versions, err := s.listVersions(ctx)
	if err != nil || versions == "" {
		return run, err
	}
	var last string
	if err := s.pool.QueryRow(ctx, `SELECT lists FROM account_rescreen_lists`).Scan(&last); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return run, fmt.Errorf("screening: the lists last screened against: %w", err)
	}
	if last == versions {
		return run, nil
	}
	var afterWS, afterName string
	for {
		rows, err := s.pool.Query(ctx, `SELECT workspace_id, name, country FROM account_holder_screenings
			WHERE (workspace_id, name) > ($1, $2) ORDER BY workspace_id, name LIMIT $3`, afterWS, afterName, rescreenBatch)
		if err != nil {
			return run, fmt.Errorf("screening: account holders: %w", err)
		}
		batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (AccountHolder, error) {
			var h AccountHolder
			return h, row.Scan(&h.WorkspaceID, &h.Name, &h.Country)
		})
		if err != nil {
			return run, fmt.Errorf("screening: account holders: %w", err)
		}
		for _, h := range batch {
			outcome, err := s.screenAccountHolder(ctx, h)
			if err != nil {
				if qerr := s.queueAccountHolder(ctx, h); qerr != nil {
					return run, errors.Join(err, qerr)
				}
				slog.Warn("screening: an account holder could not be screened again now and is queued", "workspace", h.WorkspaceID, "err", err)
				run.Skipped++
				continue
			}
			run.count(outcome)
		}
		if len(batch) < rescreenBatch {
			break
		}
		afterWS, afterName = batch[len(batch)-1].WorkspaceID, batch[len(batch)-1].Name
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO account_rescreen_lists (id, lists) VALUES (true, $1)
		ON CONFLICT (id) DO UPDATE SET lists = EXCLUDED.lists, rescreened_at = now()`, versions); err != nil {
		return run, fmt.Errorf("screening: record the lists screened against: %w", err)
	}
	slog.Info("screening: account holders screened again after a list refresh", "checked", run.Checked, "held", run.Held,
		"flagged", run.Flagged, "skipped", run.Skipped)
	return run, nil
}
