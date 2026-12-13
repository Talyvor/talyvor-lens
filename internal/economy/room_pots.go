package economy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/screening"
)

// room_pots.go — B68.41: A GROUP'S POT ON ITS ROOM'S WALLET (Talyvor Chat Phase 3, CHAT-DESIGN.md screen 6).
//
// A group's pot is its Room's wallet (internal/rooms/wallet.go), held in one currency: the wallet's account in it. A
// member adds to it with exactly today's payment to a person (PayPersonSigned): the same challenge over the same
// fields, the same passkey or phone key, the same screening, money wall and limits, and live money refused until the
// launch partner as for every payment between people. Only who receives differs: the pot's owner, into the room's
// wallet, and the same transaction records the add as that member's share (pot_shares). Its idempotency key holds the
// room, the payer, the amount and the client's key, so a retry adds once.
//
// Paying from the pot is the wallet's own payment (PayPerson with the wallet as the agent), under the wallet's rules.
// Returning the pot pays each payer back their part of what is left — the pot's balance, at most what was added and
// not yet returned — in proportion to their share, rounded down for each payer: it creates no money, and what the
// rounding leaves stays in the wallet, shown to the owner, never kept by Talyvor.

var (
	// ErrPotOwnAdd: the pot's owner adds to their own pot, which is funding their own wallet, not a share.
	ErrPotOwnAdd = errors.New("economy: this pot is yours: fund the room's wallet from your account instead")
	// ErrPotNotOpen: the pot's wallet has no account in the pot's currency yet.
	ErrPotNotOpen = errors.New("economy: this pot takes no money yet: its owner opens it again")
	// ErrPotReturn: a return without a key.
	ErrPotReturn = errors.New("economy: a return of the pot carries an idempotency key (the Idempotency-Key header), up to 128 characters")
)

// RoomPot is a room's pot as the money layer pays into and out of it: the room, its owner and wallet, and its currency.
type RoomPot struct {
	RoomID           string
	OwnerWorkspaceID string
	WalletAgentID    string
	Currency         string
}

// potTo is the pot an add pays into, and who adds.
type potTo struct {
	RoomPot
	payerWS, payerPerson string
}

// PotShare is one add to a pot, or one return from it, as the group sees it: who, how much, when. Never a balance.
type PotShare struct {
	Kind        string    `json:"kind"` // add or return
	Payer       string    `json:"payer"`
	Mine        bool      `json:"mine"`
	AmountMinor int64     `json:"amount_minor"`
	Currency    string    `json:"currency"`
	Funding     string    `json:"funding"`
	EntryID     string    `json:"entry_id"`
	Returned    bool      `json:"returned,omitempty"` // an add a return has settled
	CreatedAt   time.Time `json:"created_at"`

	id                    int64
	payerWS, payerAccount string
}

// PotHeld is what the pot holds, test and live, and — for its owner — what is not anyone's share.
type PotHeld struct {
	TestMinor int64 `json:"test_minor"`
	LiveMinor int64 `json:"live_minor"`
}

// PotLedger is a pot's money as one of the group reads it.
type PotLedger struct {
	Held   PotHeld    `json:"held"`
	Shares []PotShare `json:"shares"`
	// Remainder is what the pot holds beyond the shares still in it: the owner's own funding, and what a return's
	// rounding left. Shown to the owner only.
	Remainder *PotHeld `json:"remainder,omitempty"`
}

// PotReturn is what a return paid each payer, and what stayed in the wallet.
type PotReturn struct {
	Returned  []PotShare `json:"returned"`
	Remainder PotHeld    `json:"remainder"`
	Replayed  bool       `json:"replayed,omitempty"`
}

// potPayment makes in an add to pot by payerWS, signed by payerPerson.
func potPayment(pot RoomPot, payerWS, payerPerson string, in PersonPayment) (PersonPayment, error) {
	if c := strings.ToUpper(strings.TrimSpace(in.Currency)); c != "" && c != pot.Currency {
		return in, fmt.Errorf("%w: this pot is held in %s, not %s", ErrPersonPayment, pot.Currency, c)
	}
	in.Currency, in.To, in.AgentID = pot.Currency, "room:"+pot.RoomID, ""
	in.pot = &potTo{RoomPot: pot, payerWS: payerWS, payerPerson: payerPerson}
	return in, nil
}

// PotAddChallenge issues the challenge payerWS's add of in to pot is signed over: PersonPaymentChallenge's, over the
// same fields.
func (s *DualTokenStore) PotAddChallenge(ctx context.Context, payerWS string, pot RoomPot, in PersonPayment) (string, []string, error) {
	in, err := potPayment(pot, payerWS, "", in)
	if err != nil {
		return "", nil, err
	}
	return s.PersonPaymentChallenge(ctx, payerWS, in)
}

// AddToPotSigned adds in to pot from payerWS's account, signed by payerPerson with a over PotAddChallenge's challenge:
// PayPersonSigned to the pot's owner, into the room's wallet, recorded as payerWS's share.
func (s *DualTokenStore) AddToPotSigned(ctx context.Context, payerWS, payerPerson string, pot RoomPot, in PersonPayment, a *passkey.Assertion) (PersonPayment, error) {
	in, err := potPayment(pot, payerWS, payerPerson, in)
	if err != nil {
		return PersonPayment{}, err
	}
	return s.PayPersonSigned(ctx, payerWS, in, a)
}

// potRecipient is the pot's owner as an add pays them, and the room wallet's account in the pot's currency.
func (s *DualTokenStore) potRecipient(ctx context.Context, pot potTo, currency string) (foundPerson, string, string, error) {
	acct, err := openAgentAccount(ctx, s.pool, pot.OwnerWorkspaceID, pot.WalletAgentID, currency)
	if err != nil {
		return foundPerson{}, "", "", err
	}
	if acct == "" {
		return foundPerson{}, "", "", ErrPotNotOpen
	}
	shown, err := s.accountShownName(ctx, pot.OwnerWorkspaceID)
	if err != nil {
		return foundPerson{}, "", "", err
	}
	full, err := verifiedPersonName(ctx, s.pool, pot.OwnerWorkspaceID, "")
	if err != nil {
		return foundPerson{}, "", "", err
	}
	if full == "" {
		full = shown
	}
	return foundPerson{ShownName: shown, fullName: full, personID: "pot:" + pot.RoomID}, pot.OwnerWorkspaceID, acct, nil
}

// recordPotAdd records the add p, money entry entryID, as its payer's share of the pot, in p's transaction.
func recordPotAdd(ctx context.Context, tx pgx.Tx, pot potTo, p PersonPayment, entryID, payerName string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO pot_shares (room_id, kind, payer_workspace_id, payer_person, payer_account_id, payer_shown_name,
		amount_minor, currency, funding, entry_id) VALUES ($1, 'add', $2, $3, $4, $5, $6, $7, $8, $9)`,
		pot.RoomID, pot.payerWS, pot.payerPerson, p.FromAccountID, payerName, p.AmountMinor, p.Currency, p.Funding, entryID); err != nil {
		return fmt.Errorf("economy: the pot's share: %w", err)
	}
	return nil
}

// potHeld is what the wallet's account acct holds, test and live, in q.
func potHeld(ctx context.Context, q pgxDB, acct string) (PotHeld, error) {
	var h PotHeld
	if acct == "" {
		return h, nil
	}
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(balance_minor) FILTER (WHERE funding = 'test'), 0)::bigint,
		COALESCE(sum(balance_minor) FILTER (WHERE funding = 'live'), 0)::bigint FROM money_account_balances WHERE account_id = $1`, acct).
		Scan(&h.TestMinor, &h.LiveMinor)
	if err != nil {
		return h, fmt.Errorf("economy: the pot: %w", err)
	}
	return h, nil
}

func (h *PotHeld) of(funding string) *int64 {
	if funding == FundingLive {
		return &h.LiveMinor
	}
	return &h.TestMinor
}

// potShares reads the pot's adds and returns, oldest first; kind "add" and unsettled only when outstanding.
func potShares(ctx context.Context, q pgxDB, roomID, viewer string, outstanding bool) ([]PotShare, error) {
	rows, err := q.Query(ctx, `SELECT id, kind, payer_shown_name, payer_workspace_id, payer_account_id, amount_minor, currency, funding, entry_id,
		settled_by IS NOT NULL, created_at FROM pot_shares WHERE room_id = $1 AND (NOT $2 OR (kind = 'add' AND settled_by IS NULL))
		ORDER BY created_at, id`, roomID, outstanding)
	if err != nil {
		return nil, fmt.Errorf("economy: the pot: %w", err)
	}
	defer rows.Close()
	out := []PotShare{}
	for rows.Next() {
		var sh PotShare
		if err := rows.Scan(&sh.id, &sh.Kind, &sh.Payer, &sh.payerWS, &sh.payerAccount, &sh.AmountMinor, &sh.Currency, &sh.Funding, &sh.EntryID,
			&sh.Returned, &sh.CreatedAt); err != nil {
			return nil, fmt.Errorf("economy: the pot: %w", err)
		}
		sh.Mine = sh.payerWS == viewer
		out = append(out, sh)
	}
	return out, rows.Err()
}

// PotLedger is pot's money as viewer, one of the group, reads it: what it holds, and who added what. The remainder is
// shown to its owner only.
func (s *DualTokenStore) PotLedger(ctx context.Context, pot RoomPot, viewer string) (PotLedger, error) {
	acct, err := openAgentAccount(ctx, s.pool, pot.OwnerWorkspaceID, pot.WalletAgentID, pot.Currency)
	if err != nil {
		return PotLedger{}, err
	}
	var l PotLedger
	if l.Held, err = potHeld(ctx, s.pool, acct); err != nil {
		return PotLedger{}, err
	}
	if l.Shares, err = potShares(ctx, s.pool, pot.RoomID, viewer, false); err != nil {
		return PotLedger{}, err
	}
	if viewer == pot.OwnerWorkspaceID {
		r := l.Held
		for _, sh := range l.Shares {
			if sh.Kind == "add" && !sh.Returned {
				*r.of(sh.Funding) -= sh.AmountMinor
			}
		}
		r.TestMinor, r.LiveMinor = max(r.TestMinor, 0), max(r.LiveMinor, 0)
		l.Remainder = &r
	}
	return l, nil
}

// OpenPotAccount opens the room wallet's account in the pot's currency, if it has none, for its owner opening the pot.
func (s *DualTokenStore) OpenPotAccount(ctx context.Context, pot RoomPot) error {
	acct, err := openAgentAccount(ctx, s.pool, pot.OwnerWorkspaceID, pot.WalletAgentID, pot.Currency)
	if err != nil || acct != "" {
		return err
	}
	_, err = s.OpenCurrencyAccount(ctx, pot.OwnerWorkspaceID, pot.WalletAgentID, pot.Currency, FundingTest)
	return err
}

// ReturnPot pays each payer of pot back their part of what is left, for its owner, once under key: per funding, the
// pot's balance up to the shares still in it, split in proportion to those shares and rounded down for each payer,
// each paid to the account it was added from. Every add it returns is settled; the rounding's remainder, and anything
// beyond the shares, stays in the wallet. The same key again answers the return it made.
func (s *DualTokenStore) ReturnPot(ctx context.Context, pot RoomPot, key string) (PotReturn, error) {
	key = strings.TrimSpace(key)
	if key == "" || len(key) > 128 {
		return PotReturn{}, ErrPotReturn
	}
	if s.screener == nil {
		return PotReturn{}, fmt.Errorf("%w: no screener is set, so no money moves to a person", partners.ErrScreeningUnavailable)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PotReturn{}, fmt.Errorf("economy: return the pot: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	acct, err := openAgentAccount(ctx, tx, pot.OwnerWorkspaceID, pot.WalletAgentID, pot.Currency)
	if err != nil {
		return PotReturn{}, err
	}
	if acct == "" {
		return PotReturn{Returned: []PotShare{}}, nil
	}
	// Held for the whole return: every add to the pot holds this account for share as it posts (postMoneyTx), so an
	// add either committed before this lock — its money and its share both read below — or waits until the return is
	// done; the balance and the shares are read as one.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM money_accounts WHERE id = $1 FOR UPDATE`, acct); err != nil {
		return PotReturn{}, fmt.Errorf("economy: return the pot: %w", err)
	}
	out := PotReturn{Returned: []PotShare{}}
	// The same key again, under the lock, answers the return it made.
	rows, err := tx.Query(ctx, `SELECT payer_shown_name, payer_workspace_id, amount_minor, currency, funding, entry_id, created_at
		FROM pot_shares WHERE room_id = $1 AND kind = 'return' AND return_key = $2 ORDER BY id`, pot.RoomID, key)
	if err != nil {
		return PotReturn{}, fmt.Errorf("economy: return the pot: %w", err)
	}
	for rows.Next() {
		sh := PotShare{Kind: "return"}
		if err := rows.Scan(&sh.Payer, &sh.payerWS, &sh.AmountMinor, &sh.Currency, &sh.Funding, &sh.EntryID, &sh.CreatedAt); err != nil {
			rows.Close()
			return PotReturn{}, fmt.Errorf("economy: return the pot: %w", err)
		}
		out.Returned = append(out.Returned, sh)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return PotReturn{}, err
	}
	if out.Replayed = len(out.Returned) > 0; out.Replayed {
		out.Remainder, err = potHeld(ctx, tx, acct)
		return out, err
	}

	held, err := potHeld(ctx, tx, acct)
	if err != nil {
		return PotReturn{}, err
	}
	adds, err := potShares(ctx, tx, pot.RoomID, "", true)
	if err != nil {
		return PotReturn{}, err
	}
	// Each payer's account, per funding: the shares still in the pot.
	type part struct {
		share          PotShare
		minor, payback int64
	}
	var parts []*part
	index := map[string]*part{}
	var total PotHeld
	settled := make([]int64, 0, len(adds))
	for _, a := range adds {
		settled = append(settled, a.id)
		k := a.Funding + "\x00" + a.payerWS + "\x00" + a.payerAccount
		if index[k] == nil {
			index[k] = &part{share: a}
			parts = append(parts, index[k])
		}
		index[k].minor += a.AmountMinor
		*total.of(a.Funding) += a.AmountMinor
	}
	out.Remainder = held
	for _, p := range parts {
		f := p.share.Funding
		unspent := min(max(*held.of(f), 0), *total.of(f))
		// payback = floor(unspent × share ÷ shares), in big integers: no product overflows and nothing is rounded up.
		n := new(big.Int).Mul(big.NewInt(unspent), big.NewInt(p.minor))
		p.payback = n.Quo(n, big.NewInt(*total.of(f))).Int64()
		if p.payback <= 0 {
			continue
		}
		name, err := verifiedPersonName(ctx, tx, p.share.payerWS, "")
		if err != nil {
			return PotReturn{}, err
		}
		entryKey := "pot_return:" + pot.RoomID + ":" + key + ":" + p.share.payerAccount
		if err := s.screener.ScreenPayment(ctx, screening.Payment{WorkspaceID: pot.OwnerWorkspaceID, ID: entryKey, Capability: CapabilityCurrencyAccounts,
			Direction: "out", Counterparty: cmp.Or(name, p.share.Payer), AmountMinor: p.payback, Currency: pot.Currency, Funding: f}); err != nil {
			return PotReturn{}, err
		}
		e, err := postMoneyTx(ctx, tx, MoneyEntry{WorkspaceID: pot.OwnerWorkspaceID, Capability: CapabilityCurrencyAccounts, Kind: "pot_return",
			IdempotencyKey: entryKey, Funding: f, Memo: "The pot, returned", payeeWorkspaceID: p.share.payerWS, Postings: []MoneyPosting{
				{AccountID: acct, AmountMinor: -p.payback, Currency: pot.Currency},
				{AccountID: p.share.payerAccount, AmountMinor: p.payback, Currency: pot.Currency}}}, noPartnerPostings)
		if errors.Is(err, ErrPayeeCannotBePaid) {
			return PotReturn{}, fmt.Errorf("%w: %s cannot be paid back just now, so nothing was returned", ErrPersonCannotBePaid, p.share.Payer)
		}
		if err != nil {
			return PotReturn{}, err
		}
		sh := PotShare{Kind: "return", Payer: p.share.Payer, payerWS: p.share.payerWS, AmountMinor: p.payback, Currency: pot.Currency, Funding: f,
			EntryID: e.ID, CreatedAt: e.CreatedAt}
		if _, err := tx.Exec(ctx, `INSERT INTO pot_shares (room_id, kind, payer_workspace_id, payer_account_id, payer_shown_name, amount_minor,
			currency, funding, entry_id, return_key) VALUES ($1, 'return', $2, $3, $4, $5, $6, $7, $8, $9)`,
			pot.RoomID, p.share.payerWS, p.share.payerAccount, p.share.Payer, p.payback, pot.Currency, f, e.ID, key); err != nil {
			return PotReturn{}, fmt.Errorf("economy: return the pot: %w", err)
		}
		*out.Remainder.of(f) -= p.payback
		out.Returned = append(out.Returned, sh)
	}
	// Exactly the adds read above: one that lands after them is still in the pot.
	if _, err := tx.Exec(ctx, `UPDATE pot_shares SET settled_by = $2 WHERE id = ANY($1) AND settled_by IS NULL`, settled, key); err != nil {
		return PotReturn{}, fmt.Errorf("economy: return the pot: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return PotReturn{}, fmt.Errorf("economy: return the pot: %w", err)
	}
	return out, nil
}
