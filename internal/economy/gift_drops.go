package economy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/talyvor/lens/internal/partners"
	"github.com/talyvor/lens/internal/passkey"
	"github.com/talyvor/lens/internal/screening"
)

// gift_drops.go — B68.42: GIFT DROPS IN A GROUP, EQUAL SHARES CLAIMED ONCE EACH (Talyvor Chat Phase 3).
//
// A member drops a gift in a group chat: a total and a number of shares, always equal (no random amounts: they read
// like a game of chance). The sender signs once, with Face ID or the passkey, over a challenge naming the group, the
// total, the currency, the number of shares and the expiry — at most 24 hours — with the account, the funding, the
// note and the idempotency key, so the signature makes no other drop. Nothing moves when it is dropped.
//
// Each person in the group may claim one share, once. A claim is a payment from the sender to the claimer through
// today's pay-a-person path (PayPerson), under the sender's signed drop instead of a signature of its own: the claimer
// screened against the sanctions lists by their verified name, the money wall, the sender's account and its balance
// checked at that moment, one entry of two postings. One share a person: by their chat id and by who they are. A
// refusal on the sender's side reads to the claimer as ErrGiftUnpaid, never as the sender's balance or standing. Its idempotency key is the drop, the claimer and the share. A
// claim that fails — screening, an account that can't cover it, a frozen side — moves nothing and the share stays
// with the sender. Shares round down: each is floor(total ÷ shares), and what isn't claimed by the expiry, with the
// rounding's remainder, was never taken. The sender can't claim their own, and agents neither drop nor claim.
//
// The chat draws the drop as a card from this record (GiftDropOf), never from a message.

var (
	// ErrGiftDrop is a drop that isn't a positive total in GBP, EUR, USD or USDC, split into at least one share of at
	// least one minor unit, expiring within 24 hours, with an idempotency key.
	ErrGiftDrop = errors.New("economy: invalid gift drop")
	// ErrGiftDropNotFound is a drop that isn't, or isn't in a chat the person is in.
	ErrGiftDropNotFound = errors.New("economy: no such gift drop")
	// ErrGiftDropAgent is an agent dropping or claiming a gift.
	ErrGiftDropAgent = errors.New("economy: an agent neither drops gifts nor claims them: only a person does")
	// ErrGiftDropKey is a sender without a passkey or the phone app's key, which a drop is signed with.
	ErrGiftDropKey = errors.New("economy: a gift drop is signed with your passkey or the phone app's key. Add one first")
	// ErrGiftDropUnsigned is a drop without a signature over its challenge.
	ErrGiftDropUnsigned = errors.New("economy: sign this gift drop's challenge with your passkey or the phone app")
	// ErrGiftOwnClaim is the sender claiming their own drop.
	ErrGiftOwnClaim = errors.New("economy: this gift is yours: the people in the chat claim it")
	// ErrGiftClaimed is a second claim by the same person.
	ErrGiftClaimed = errors.New("economy: you have claimed your share of this gift")
	// ErrGiftDropExpired is a claim after the drop's expiry.
	ErrGiftDropExpired = errors.New("economy: this gift has expired: what wasn't claimed stayed with the sender")
	// ErrGiftDropEmpty is a claim after every share was claimed.
	ErrGiftDropEmpty = errors.New("economy: every share of this gift has been claimed")
	// ErrGiftUnpaid is a claim refused on the sender's side — their account, its balance, its standing — which the
	// claimer is told nothing more of.
	ErrGiftUnpaid = errors.New("economy: this gift can't be paid out just now")
	// ErrGiftClaimerUnverified is a claimer who hasn't confirmed who they are, as every person paid has.
	ErrGiftClaimerUnverified = errors.New("economy: confirm who you are before you claim: a person is paid only once they have")

	// errGiftShareTaken is another claim taking the share this one read as next; the claim reads again.
	errGiftShareTaken = errors.New("economy: the share was just claimed")
)

// GiftDropMaxTTL is the longest a drop stays open.
const GiftDropMaxTTL = 24 * time.Hour

// GiftDropDraft is a drop as its sender asks for it.
type GiftDropDraft struct {
	TotalMinor     int64     `json:"total_minor"`
	Currency       string    `json:"currency"`
	Shares         int       `json:"shares"`
	ExpiresAt      time.Time `json:"expires_at"`
	AccountID      string    `json:"account_id"` // the account it pays from; "" for the company's in the currency
	Funding        string    `json:"funding"`
	Note           string    `json:"note"`
	IdempotencyKey string    `json:"idempotency_key"`
}

func (d *GiftDropDraft) normalise(now time.Time) error {
	d.Currency = strings.ToUpper(strings.TrimSpace(d.Currency))
	d.AccountID = strings.TrimSpace(d.AccountID)
	d.Note = strings.Join(strings.Fields(d.Note), " ")
	d.IdempotencyKey = strings.TrimSpace(d.IdempotencyKey)
	d.ExpiresAt = d.ExpiresAt.UTC().Truncate(time.Second)
	if d.Funding == "" {
		d.Funding = FundingTest
	}
	bad := func(msg string) error { return fmt.Errorf("%w: %s", ErrGiftDrop, msg) }
	_, known := MoneyCurrencies[d.Currency]
	switch {
	case !known:
		return bad(fmt.Sprintf("a gift is in GBP, EUR, USD or USDC, not %q", d.Currency))
	case d.TotalMinor <= 0:
		return bad("a gift's total_minor is a positive number of pence, cents or millionths of a USDC")
	case d.Shares < 1 || d.Shares > ChatGroupMaxPeople:
		return bad(fmt.Sprintf("a gift is split into 1 to %d shares", ChatGroupMaxPeople))
	case d.TotalMinor/int64(d.Shares) < 1:
		return bad("each share is at least one penny, cent or millionth of a USDC")
	case !d.ExpiresAt.After(now) || d.ExpiresAt.After(now.Add(GiftDropMaxTTL)):
		return bad("a gift expires within 24 hours (expires_at)")
	case d.Funding != FundingTest && d.Funding != FundingLive:
		return bad(fmt.Sprintf("funding is test or live, not %q", d.Funding))
	case d.IdempotencyKey == "" || len(d.IdempotencyKey) > 128:
		return bad("a gift carries an idempotency key (the Idempotency-Key header), up to 128 characters")
	case len(d.Note) > 140:
		return bad("a gift's note is up to 140 characters")
	}
	return nil
}

// giftDropPurpose binds a challenge to one drop exactly as asked: the group, the total, the currency, the shares and
// the expiry, with the account, the funding, the note and the key.
func giftDropPurpose(groupID []byte, d GiftDropDraft) string {
	h := sha256.Sum256([]byte(strings.Join([]string{b64url.EncodeToString(groupID), strconv.FormatInt(d.TotalMinor, 10), d.Currency,
		strconv.Itoa(d.Shares), strconv.FormatInt(d.ExpiresAt.Unix(), 10), d.AccountID, d.Funding, d.Note, d.IdempotencyKey}, "\x00")))
	return "gift_drop:" + hex.EncodeToString(h[:])
}

// GiftDrop is a drop as one of its chat's people reads it: what the card in the thread draws.
type GiftDrop struct {
	ID         string    `json:"id"`
	GroupID    string    `json:"group_id"` // base64url
	From       string    `json:"from"`     // the sender's shown name
	TotalMinor int64     `json:"total_minor"`
	Currency   string    `json:"currency"`
	Shares     int       `json:"shares"`
	ShareMinor int64     `json:"share_minor"`
	SharesLeft int       `json:"shares_left"`
	Funding    string    `json:"funding"`
	Note       string    `json:"note,omitempty"`
	ExpiresAt  time.Time `json:"expires_at"`
	Expired    bool      `json:"expired"`
	Mine       bool      `json:"mine"`      // the reader dropped it
	Claimed    bool      `json:"claimed"`   // the reader claimed their share
	MayClaim   bool      `json:"may_claim"` // the reader may claim a share now
	CreatedAt  time.Time `json:"created_at"`

	group                     []byte
	senderWS, senderUser, acc string
	idemKey                   string
}

// GiftClaim is one claimed share.
type GiftClaim struct {
	Share       int       `json:"share"`
	AmountMinor int64     `json:"amount_minor"`
	Currency    string    `json:"currency"`
	Funding     string    `json:"funding"`
	EntryID     string    `json:"entry_id"`
	CreatedAt   time.Time `json:"created_at"`
}

// giftClaim is the claim a payment pays: the drop, who claims, and the share.
type giftClaim struct {
	dropID, claimerUser string
	share               int
}

// giftChatPerson is userID's standing in groupID for a gift: ErrGiftDropNotFound when they hold none, ErrGiftDropAgent
// for an agent.
func giftChatPerson(ctx context.Context, tx pgx.Tx, groupID []byte, userID string) error {
	if isChatAgent(userID) {
		return ErrGiftDropAgent
	}
	role, err := chatGroupRole(ctx, tx, groupID, userID)
	if err != nil {
		return err
	}
	if role == "" {
		return fmt.Errorf("%w: no such chat", ErrGiftDropNotFound)
	}
	return nil
}

// GiftDropChallenge issues the challenge senderWS's person userID signs to drop d in groupID, and the workspace's
// passkeys that may sign it; its device keys sign it too.
func (s *DualTokenStore) GiftDropChallenge(ctx context.Context, senderWS, userID string, groupID []byte, d GiftDropDraft) (string, []string, error) {
	if err := d.normalise(time.Now()); err != nil {
		return "", nil, err
	}
	if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return giftChatPerson(ctx, tx, groupID, userID) }); err != nil {
		return "", nil, err
	}
	keys, err := s.ListPasskeys(ctx, senderWS)
	if err != nil {
		return "", nil, err
	}
	creds := []string{}
	for _, k := range keys {
		creds = append(creds, k.CredentialID)
	}
	c, err := s.newChallenge(ctx, senderWS, giftDropPurpose(groupID, d))
	return c, creds, err
}

const giftDropColumns = `id, group_id, sender_workspace_id, sender_user_id, sender_account_id, total_minor, currency, shares, share_minor,
	funding, note, idempotency_key, expires_at, created_at, now() >= expires_at,
	(SELECT count(*) FROM gift_claims c WHERE c.drop_id = gift_drops.id)`

func scanGiftDrop(row pgx.Row) (GiftDrop, error) {
	var d GiftDrop
	var claimed int
	err := row.Scan(&d.ID, &d.group, &d.senderWS, &d.senderUser, &d.acc, &d.TotalMinor, &d.Currency, &d.Shares, &d.ShareMinor,
		&d.Funding, &d.Note, &d.idemKey, &d.ExpiresAt, &d.CreatedAt, &d.Expired, &claimed)
	if errors.Is(err, pgx.ErrNoRows) {
		return GiftDrop{}, ErrGiftDropNotFound
	}
	if err != nil {
		return GiftDrop{}, fmt.Errorf("economy: gift drops: %w", err)
	}
	d.GroupID = b64url.EncodeToString(d.group)
	d.SharesLeft = max(d.Shares-claimed, 0)
	return d, nil
}

// DropGift drops d in groupID from senderWS, signed by its person userID with a over GiftDropChallenge's challenge.
// Nothing moves until a share is claimed. The same key again answers the drop it made.
func (s *DualTokenStore) DropGift(ctx context.Context, senderWS, userID string, groupID []byte, d GiftDropDraft, a *passkey.Assertion) (GiftDrop, error) {
	if err := d.normalise(time.Now()); err != nil {
		return GiftDrop{}, err
	}
	replay := func() (GiftDrop, bool, error) {
		made, err := scanGiftDrop(s.pool.QueryRow(ctx, `SELECT `+giftDropColumns+` FROM gift_drops WHERE sender_workspace_id = $1 AND idempotency_key = $2`,
			senderWS, d.IdempotencyKey))
		if errors.Is(err, ErrGiftDropNotFound) {
			return GiftDrop{}, false, nil
		}
		if err != nil {
			return GiftDrop{}, true, err
		}
		if string(made.group) != string(groupID) || made.TotalMinor != d.TotalMinor || made.Currency != d.Currency || made.Shares != d.Shares ||
			!made.ExpiresAt.Equal(d.ExpiresAt) || made.Funding != d.Funding || made.Note != d.Note || (d.AccountID != "" && made.acc != d.AccountID) {
			return GiftDrop{}, true, ErrIdempotencyKeyReused
		}
		made, err = s.giftDropFor(ctx, made, userID)
		return made, true, err
	}
	if made, ok, err := replay(); ok || err != nil {
		return made, err
	}
	if err := checkMoneySide(ctx, s.pool, senderWS, "currency", moneyKindOf(d.Currency)); err != nil {
		return GiftDrop{}, err
	}
	id, err := randomID("gd_")
	if err != nil {
		return GiftDrop{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return GiftDrop{}, fmt.Errorf("economy: gift drops: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := giftChatPerson(ctx, tx, groupID, userID); err != nil {
		return GiftDrop{}, err
	}
	keys, err := workspaceKeys(ctx, tx, senderWS)
	if err != nil {
		return GiftDrop{}, err
	}
	if keys == 0 {
		return GiftDrop{}, ErrGiftDropKey
	}
	if err := liveKeyFirst(ctx, tx, senderWS, d.Funding); err != nil {
		return GiftDrop{}, err
	}
	if err := s.authorizeSignedTx(ctx, tx, senderWS, giftDropPurpose(groupID, d), a, ErrGiftDropUnsigned); err != nil {
		return GiftDrop{}, err
	}
	var acct string
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT id FROM money_accounts WHERE workspace_id = $1 AND purpose = 'company'
		AND currency = $2 AND status = 'open' AND ($3 = '' OR id = $3) ORDER BY created_at LIMIT 1), '')`,
		senderWS, d.Currency, d.AccountID).Scan(&acct); err != nil {
		return GiftDrop{}, fmt.Errorf("economy: gift drops: %w", err)
	}
	if acct == "" {
		return GiftDrop{}, fmt.Errorf("%w: no open %s account to give from", ErrMoneyAccountNotFound, d.Currency)
	}
	tag, err := tx.Exec(ctx, `INSERT INTO gift_drops (id, group_id, sender_workspace_id, sender_user_id, sender_account_id, total_minor, currency,
		shares, share_minor, funding, note, idempotency_key, expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		ON CONFLICT (sender_workspace_id, idempotency_key) DO NOTHING`,
		id, groupID, senderWS, userID, acct, d.TotalMinor, d.Currency, d.Shares, d.TotalMinor/int64(d.Shares), d.Funding, d.Note, d.IdempotencyKey,
		d.ExpiresAt)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23514" {
			return GiftDrop{}, fmt.Errorf("%w: a gift expires within 24 hours (expires_at)", ErrGiftDrop)
		}
		return GiftDrop{}, fmt.Errorf("economy: gift drops: %w", err)
	}
	if tag.RowsAffected() == 0 { // the same key, dropped at once: the other made it
		_ = tx.Rollback(ctx)
		made, _, err := replay()
		return made, err
	}
	if err := tx.Commit(ctx); err != nil {
		return GiftDrop{}, fmt.Errorf("economy: gift drops: %w", err)
	}
	return s.GiftDropOf(ctx, userID, id)
}

// GiftDropOf is the drop dropID as userID, one of its chat's people, reads it; ErrGiftDropNotFound to anyone else.
func (s *DualTokenStore) GiftDropOf(ctx context.Context, userID, dropID string) (GiftDrop, error) {
	d, err := scanGiftDrop(s.pool.QueryRow(ctx, `SELECT `+giftDropColumns+` FROM gift_drops WHERE id = $1`, dropID))
	if err != nil {
		return GiftDrop{}, err
	}
	if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return giftChatPerson(ctx, tx, d.group, userID) }); err != nil {
		if errors.Is(err, ErrGiftDropAgent) {
			return GiftDrop{}, err
		}
		return GiftDrop{}, ErrGiftDropNotFound
	}
	return s.giftDropFor(ctx, d, userID)
}

// giftDropFor fills in d as userID reads it.
func (s *DualTokenStore) giftDropFor(ctx context.Context, d GiftDrop, userID string) (GiftDrop, error) {
	var err error
	if d.From, err = s.accountShownName(ctx, d.senderWS); err != nil {
		return GiftDrop{}, err
	}
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM gift_claims WHERE drop_id = $1 AND claimer_user_id = $2)`, d.ID, userID).
		Scan(&d.Claimed); err != nil {
		return GiftDrop{}, fmt.Errorf("economy: gift drops: %w", err)
	}
	d.Mine = d.senderUser == userID
	d.MayClaim = !d.Mine && !d.Claimed && !d.Expired && d.SharesLeft > 0
	return d, nil
}

// ClaimGiftDrop pays userID, one of the drop's chat's people, one share of dropID: a payment from the sender to them
// through pay-a-person under the sender's signed drop. Each person claims once; a claim that fails moves nothing.
func (s *DualTokenStore) ClaimGiftDrop(ctx context.Context, userID, dropID string) (GiftClaim, GiftDrop, error) {
	for range 8 {
		d, err := s.GiftDropOf(ctx, userID, dropID)
		switch {
		case err != nil:
			return GiftClaim{}, GiftDrop{}, err
		case d.Mine:
			return GiftClaim{}, d, ErrGiftOwnClaim
		case d.Claimed:
			return GiftClaim{}, d, ErrGiftClaimed
		case d.Expired:
			return GiftClaim{}, d, ErrGiftDropExpired
		case d.SharesLeft == 0:
			return GiftClaim{}, d, ErrGiftDropEmpty
		}
		g := &giftClaim{dropID: d.ID, claimerUser: userID, share: d.Shares - d.SharesLeft + 1}
		paid, err := s.PayPerson(ctx, d.senderWS, PersonPayment{To: "gift:" + d.ID, AccountID: d.acc, AmountMinor: d.ShareMinor,
			Currency: d.Currency, Funding: d.Funding, Note: d.Note, IdempotencyKey: "gift:" + d.ID, gift: g})
		if errors.Is(err, errGiftShareTaken) {
			continue
		}
		if err != nil {
			return GiftClaim{}, d, claimerSees(err)
		}
		d, err = s.GiftDropOf(ctx, userID, dropID)
		return GiftClaim{Share: g.share, AmountMinor: paid.AmountMinor, Currency: paid.Currency, Funding: paid.Funding, EntryID: paid.ID,
			CreatedAt: paid.CreatedAt}, d, err
	}
	return GiftClaim{}, GiftDrop{}, fmt.Errorf("%w: try again", errGiftShareTaken)
}

// claimerSees is err as the claimer reads it: their own refusals as they are, and the sender's side — what their
// account holds, its standing, its kind of money — as ErrGiftUnpaid, never the sender's balance or state.
func claimerSees(err error) error {
	for _, own := range []error{ErrGiftDropNotFound, ErrGiftDropAgent, ErrGiftOwnClaim, ErrGiftClaimed, ErrGiftDropExpired, ErrGiftDropEmpty,
		ErrGiftClaimerUnverified, ErrPersonCurrency, partners.ErrScreeningUnavailable} {
		if errors.Is(err, own) {
			return err
		}
	}
	if errors.As(err, new(*screening.Refusal)) {
		return err
	}
	return ErrGiftUnpaid
}

// giftRecipient is the claimer as a share pays them, and the account it arrives in: their verified person, into the
// account they receive into, as pay-a-person finds it.
func (s *DualTokenStore) giftRecipient(ctx context.Context, g giftClaim, currency string) (foundPerson, string, string, error) {
	to, found, err := s.foundBy(ctx, "contact", g.claimerUser)
	if err != nil {
		return foundPerson{}, "", "", err
	}
	if !found {
		return foundPerson{}, "", "", ErrGiftClaimerUnverified
	}
	ws, acct, err := s.receivingAccount(ctx, to, currency)
	if errors.Is(err, ErrPersonCurrency) {
		return foundPerson{}, "", "", fmt.Errorf("%w: you hold no %s account to receive this gift into. Open one, then claim", ErrPersonCurrency, currency)
	}
	return to, ws, acct, err
}

// giftStillClaimable holds the drop inside tx and refuses g, paying the person to, unless its claimer is still one of
// the chat's people and not the sender — by their chat id or any account of theirs — the drop hasn't expired, neither
// they nor any chat id of the same person has claimed, and g's share is the next one of those left.
func giftStillClaimable(ctx context.Context, tx pgx.Tx, g giftClaim, to foundPerson) error {
	var group []byte
	var shares, claimed int
	var expired, mine bool
	err := tx.QueryRow(ctx, `SELECT group_id, shares, now() >= expires_at, sender_user_id = $2 OR sender_workspace_id = $3
		OR sender_workspace_id IN (SELECT workspace_id FROM person_accounts WHERE person_key = $4 AND $4 <> '')
		FROM gift_drops WHERE id = $1 FOR UPDATE`, g.dropID, g.claimerUser, to.firstID, to.personKey).Scan(&group, &shares, &expired, &mine)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrGiftDropNotFound
	}
	if err != nil {
		return fmt.Errorf("economy: gift drops: %w", err)
	}
	if err := giftChatPerson(ctx, tx, group, g.claimerUser); err != nil {
		return err
	}
	var already bool
	if err := tx.QueryRow(ctx, `SELECT count(*), bool_or(claimer_user_id = $2 OR claimer_person_id = $3) IS TRUE FROM gift_claims WHERE drop_id = $1`,
		g.dropID, g.claimerUser, to.personID).Scan(&claimed, &already); err != nil {
		return fmt.Errorf("economy: gift drops: %w", err)
	}
	switch {
	case mine:
		return ErrGiftOwnClaim
	case expired:
		return ErrGiftDropExpired
	case already:
		return ErrGiftClaimed
	case claimed >= shares:
		return ErrGiftDropEmpty
	case g.share != claimed+1:
		return errGiftShareTaken
	}
	return nil
}

// recordGiftClaim records g, paid by money entry entryID to the person to into claimerWS's account, in the payment's
// transaction.
func recordGiftClaim(ctx context.Context, tx pgx.Tx, g giftClaim, to foundPerson, claimerWS, entryID string, amount int64) error {
	if _, err := tx.Exec(ctx, `INSERT INTO gift_claims (drop_id, share, claimer_workspace_id, claimer_user_id, claimer_person_id, amount_minor, entry_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, g.dropID, g.share, claimerWS, g.claimerUser, to.personID, amount, entryID); err != nil {
		return fmt.Errorf("economy: the gift's claim: %w", err)
	}
	return nil
}
