package economy

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/talyvor/lens/internal/screening"
)

// account_review.go — B30.149: AN ACCOUNT HELD FOR REVIEW CAN SIGN IN AND READ, AND MOVES NO MONEY. Its holder matched
// a sanctions list exactly (internal/screening ScreenAccountHolder), and until an operator releases the case every
// money capability that refuses a frozen workspace refuses it too (freezeRefusal), and every money route (cmd/lens
// reviewGate). What the person is told is one neutral sentence, never the list, the match or why.

// AccountReviewSentence is all a held account is told, on every refusal and on its account.
const AccountReviewSentence = "We're checking a few details on your account. We'll be in touch."

// ErrAccountUnderReview: the account is held for review.
var ErrAccountUnderReview = errors.New("economy: refused: the account is held for review")

// ReviewHold is an account held for review.
type ReviewHold struct {
	WorkspaceID string `json:"workspace_id"`
}

// AccountHolderScreener screens an account's holder by name: *screening.Screener.
type AccountHolderScreener interface {
	ScreenAccountHolder(ctx context.Context, h screening.AccountHolder) (string, error)
}

// SetAccountHolderScreener is what screens the names an identity or company check is asked for (B30.149).
func (s *DualTokenStore) SetAccountHolderScreener(sc AccountHolderScreener) { s.holderScreener = sc }

// AccountUnderReview says whether workspaceID is held for review.
func (s *DualTokenStore) AccountUnderReview(ctx context.Context, workspaceID string) (bool, error) {
	return screening.AccountHeld(ctx, s.pool, workspaceID)
}

// reviewHold is the hold on workspaceID now, or nil.
func reviewHold(ctx context.Context, q pgxDB, workspaceID string) (*ReviewHold, error) {
	held, err := screening.AccountHeld(ctx, q, workspaceID)
	if err != nil || !held {
		return nil, err
	}
	return &ReviewHold{WorkspaceID: workspaceID}, nil
}

// screenCheckedHolders screens the names an identity or company check was asked for: the person, with their date of
// birth and country, or the company and each of its directors and people with significant control. A screening that
// cannot run is queued by the screener; nothing here stops the check.
func (s *DualTokenStore) screenCheckedHolders(ctx context.Context, workspaceID string, in VerificationRequest) {
	if s.holderScreener == nil || (in.Level != LevelIdentity && in.Level != LevelCompany) {
		return
	}
	holders := []screening.AccountHolder{{WorkspaceID: workspaceID, Name: in.Name, Country: in.Country}}
	if in.Level == LevelIdentity {
		holders[0].DateOfBirth = in.DateOfBirth
	}
	seen := map[string]bool{strings.ToLower(strings.Join(strings.Fields(in.Name), " ")): true}
	for _, n := range slices.Concat(in.Directors, in.SignificantControl) {
		key := strings.ToLower(strings.Join(strings.Fields(n), " "))
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		holders = append(holders, screening.AccountHolder{WorkspaceID: workspaceID, Name: n})
	}
	for _, h := range holders {
		if _, err := s.holderScreener.ScreenAccountHolder(ctx, h); err != nil {
			slog.Error("economy: verification: an account holder was neither screened nor queued", "workspace", workspaceID, "err", err)
		}
	}
}
