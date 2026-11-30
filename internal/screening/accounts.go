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

// screenAccountHolder screens h now, opening its case on a match.
func (s *Screener) screenAccountHolder(ctx context.Context, h AccountHolder) (string, error) {
	c := Case{WorkspaceID: h.WorkspaceID, SubjectKind: SubjectAccount, SubjectID: h.WorkspaceID, Name: h.Name}
	prior, err := s.caseFor(ctx, c)
	switch {
	case err == nil:
		return prior.Outcome, nil
	case !errors.Is(err, pgx.ErrNoRows):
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

// AccountRun is what one run over the queued account holders did: how many names were checked, how many held their
// account and how many were flagged for review. Counts only: never a name.
type AccountRun struct {
	Checked int `json:"checked"`
	Held    int `json:"held"`
	Flagged int `json:"flagged"`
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
			continue
		}
		if _, err := s.pool.Exec(ctx, `DELETE FROM account_screenings_pending WHERE workspace_id = $1 AND name = $2`, h.WorkspaceID, h.Name); err != nil {
			return run, fmt.Errorf("screening: queued account holders: %w", err)
		}
		run.Checked++
		switch outcome {
		case partners.ScreenHit:
			run.Held++
		case partners.ScreenReview:
			run.Flagged++
		}
	}
	if run.Checked > 0 {
		slog.Info("screening: queued account holders screened", "checked", run.Checked, "held", run.Held, "flagged", run.Flagged)
	}
	return run, nil
}
