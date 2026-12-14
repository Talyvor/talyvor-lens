package economy

import (
	"context"
	"errors"
	"fmt"

	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
)

// traveller_show.go — B69.48: SHOWING A TRAVELLER'S DETAILS TO THE OWNER, ONCE A PASSKEY SIGNS (screen 20's "Show with
// your passkey" and the phone's "Show with Face ID").
//
// A traveller is read back masked (travellers.go). To see one traveller's details, the owner signs a challenge naming
// that traveller with one of the workspace's passkeys or the phone's device key; the assertion is spent once, so it
// shows that traveller once and no other. A workspace with no live key cannot be shown any: there is nothing to sign.

var (
	// ErrTravellerShowNoKey: the workspace has no live passkey or device key to sign a showing with.
	ErrTravellerShowNoKey = errors.New("economy: a traveller's details are shown only once your passkey or the phone's Face ID signs, and this workspace has neither yet")
	// ErrTravellerShowUnsigned: a showing that carried no assertion.
	ErrTravellerShowUnsigned = errors.New("economy: a traveller's details are shown only once your passkey or the phone's Face ID signs")
)

// travellerShowPurpose binds a challenge to showing exactly one traveller, so an assertion for one shows no other.
func travellerShowPurpose(id string) string { return "traveller_show:" + id }

func travellerKept(ctx context.Context, q pgxQuerier, workspaceID, id string) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM travellers WHERE workspace_id = $1 AND id = $2)`, workspaceID, id).Scan(&ok); err != nil {
		return fmt.Errorf("economy: travellers: %w", err)
	}
	if !ok {
		return ErrTravellerNotFound
	}
	return nil
}

// TravellerShowChallenge issues the challenge showing traveller id of workspaceID is signed over, with the workspace's
// passkeys that may sign it (the phone's device key signs the challenge itself).
func (s *DualTokenStore) TravellerShowChallenge(ctx context.Context, workspaceID, id string) (challenge string, credentialIDs []string, err error) {
	if err := travellerKept(ctx, s.pool, workspaceID, id); err != nil {
		return "", nil, err
	}
	var live int
	if err := s.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM workspace_passkeys WHERE workspace_id = $1 AND removed_at IS NULL AND revoked_at IS NULL)
		+ (SELECT count(*) FROM workspace_device_keys WHERE workspace_id = $1 AND revoked_at IS NULL)`, workspaceID).Scan(&live); err != nil {
		return "", nil, fmt.Errorf("economy: passkeys: %w", err)
	}
	if live == 0 {
		return "", nil, ErrTravellerShowNoKey
	}
	return s.agentChallenge(ctx, workspaceID, "", travellerShowPurpose(id))
}

// ShowTraveller opens traveller id of workspaceID's details for its owner, with a's assertion over
// TravellerShowChallenge's challenge for that traveller, which it spends. Without one nothing is opened.
func (s *DualTokenStore) ShowTraveller(ctx context.Context, workspaceID, id string, a *passkey.Assertion) (partners.TravellerDetails, error) {
	if s.travellerRing == nil {
		return partners.TravellerDetails{}, ErrTravellerNoCustody
	}
	if err := travellerKept(ctx, s.pool, workspaceID, id); err != nil {
		return partners.TravellerDetails{}, err
	}
	if a == nil {
		return partners.TravellerDetails{}, ErrTravellerShowUnsigned
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return partners.TravellerDetails{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.spendAssertion(ctx, tx, workspaceID, travellerShowPurpose(id), *a); err != nil {
		return partners.TravellerDetails{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return partners.TravellerDetails{}, err
	}
	details, _, err := s.openTravellers(ctx, workspaceID, []string{id})
	if err != nil {
		return partners.TravellerDetails{}, err
	}
	return details[0], nil
}
