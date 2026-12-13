package economy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/partners"
)

// B68.35 — a link for someone not on Talyvor yet. A person whose identity check stands sends a link: shared through
// the phone's share sheet, or texted to one UK number. It opens sign-up; once the one who opened it has a handle and a
// passed identity check, using the link makes the two contacts. A link works once and for ChatInviteDays days; only
// its token's SHA-256 is kept. Texts are limited a person a day, and a number that answered STOP is never texted
// again. The number itself is never kept: only its SHA-256, and only once it answered STOP.

// ChatInviteDays is how long a link works.
const ChatInviteDays = 14

// ChatInviteLinkBase is where a link opens: the token follows it.
const ChatInviteLinkBase = "https://app.talyvor.com/invite/"

var (
	// ErrChatInviteGone is a link that was used, has expired, or that the one opening it may not use: they are told
	// the same, so a link says nothing of who blocked whom.
	ErrChatInviteGone = errors.New("economy: this link was used or has expired")
	// ErrChatInviteOwn is a person opening their own link.
	ErrChatInviteOwn = errors.New("economy: this is your own link")
	// ErrChatInviteNumber is a number an invite can't be texted to: one UK number at a time.
	ErrChatInviteNumber = errors.New("economy: an invite is texted to one UK number, starting +44")
	// ErrChatInviteTextsOff is any text while invites are not texted at all: LENS_CHAT_INVITE_TEXTS_PER_DAY unset or 0.
	ErrChatInviteTextsOff = errors.New("economy: invites are not texted; share the link instead")
	// ErrChatInviteTexts is a person who texted their invites for the day.
	ErrChatInviteTexts = errors.New("economy: you have texted all your invites for today; share the link instead")
	// ErrChatInviteNotTexted is a number the text was not sent to, whether it answered STOP or the sender refused it.
	ErrChatInviteNotTexted = errors.New("economy: we can't text this number; share the link instead")
)

// chatInviteToken is a link's token: 24 random bytes, 32 characters base64url.
var chatInviteToken = regexp.MustCompile(`^[A-Za-z0-9_-]{32}$`)

// ChatInvite is a link as the person who made it sees it.
type ChatInvite struct {
	ID        string    `json:"id"`
	Link      string    `json:"link,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ChatInviteView is what a link shows whoever opens it: the name its sender chose and when it stops working.
type ChatInviteView struct {
	Name      string    `json:"name"`
	ExpiresAt time.Time `json:"expires_at"`
}

// SetChatInviteTextsPerDay sets how many invites a person may text a day; 0 or less, the default, texts none: a text
// to someone not on Talyvor needs their consent first, so Nick switches texting on by setting the number.
func (s *DualTokenStore) SetChatInviteTextsPerDay(n int) { s.inviteTextsPerDay = n }

func personInviteDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// chatInviter is caller's own profile when they may send a link: a handle and a standing identity check.
func (s *DualTokenStore) chatInviter(ctx context.Context, caller string) error {
	me, err := s.ChatProfile(ctx, caller)
	if err != nil {
		return err
	}
	if !me.IdentityChecked {
		return ErrChatIdentityNeeded
	}
	return nil
}

// insertChatInvite keeps a new link of caller's sent via "link" or "text", and answers it with its token's link.
func insertChatInvite(ctx context.Context, q pgxDB, workspaceID, caller, via string) (ChatInvite, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return ChatInvite{}, fmt.Errorf("economy: chat invites: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	id, err := randomID("ci_")
	if err != nil {
		return ChatInvite{}, err
	}
	inv := ChatInvite{ID: id, Link: ChatInviteLinkBase + token}
	err = q.QueryRow(ctx, `INSERT INTO chat_invites (id, token_sha256, inviter_id, workspace_id, via, expires_at)
		VALUES ($1, $2, $3, $4, $5, now() + make_interval(days => $6)) RETURNING expires_at`,
		id, personInviteDigest(token), caller, workspaceID, via, ChatInviteDays).Scan(&inv.ExpiresAt)
	if err != nil {
		return ChatInvite{}, fmt.Errorf("economy: chat invites: %w", err)
	}
	return inv, nil
}

// MakeChatInvite makes caller a link to share.
func (s *DualTokenStore) MakeChatInvite(ctx context.Context, workspaceID, caller string) (ChatInvite, error) {
	if err := s.chatInviter(ctx, caller); err != nil {
		return ChatInvite{}, err
	}
	return insertChatInvite(ctx, s.pool, workspaceID, caller, "link")
}

// TextChatInvite texts a new link of caller's to the UK number phone through texter: never while texting is off, never
// to a number that answered STOP, and no more than the day's limit. A number the sender refuses as unsubscribed is kept, hashed, and never
// texted again. Nothing is kept of a text that was not sent.
func (s *DualTokenStore) TextChatInvite(ctx context.Context, workspaceID, caller, phone string, texter partners.InviteTexter) (ChatInvite, error) {
	perDay := s.inviteTextsPerDay
	if perDay <= 0 {
		return ChatInvite{}, ErrChatInviteTextsOff
	}
	number := personPhone(phone)
	if !strings.HasPrefix(number, "+44") {
		return ChatInvite{}, ErrChatInviteNumber
	}
	me, err := s.ChatProfile(ctx, caller)
	if err != nil {
		return ChatInvite{}, err
	}
	if !me.IdentityChecked {
		return ChatInvite{}, ErrChatIdentityNeeded
	}
	digest := ChatPhoneDigest(number)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ChatInvite{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('chat_invite_texts:' || $1, 0))`, caller); err != nil {
		return ChatInvite{}, fmt.Errorf("economy: chat invites: %w", err)
	}
	var stopped bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat_text_stops WHERE phone_sha256 = $1)`, digest).Scan(&stopped); err != nil {
		return ChatInvite{}, fmt.Errorf("economy: chat invites: %w", err)
	}
	if stopped {
		return ChatInvite{}, ErrChatInviteNotTexted
	}
	var today int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM chat_invites
		WHERE inviter_id = $1 AND via = 'text' AND created_at > now() - interval '1 day'`, caller).Scan(&today); err != nil {
		return ChatInvite{}, fmt.Errorf("economy: chat invites: %w", err)
	}
	if today >= perDay {
		return ChatInvite{}, ErrChatInviteTexts
	}
	inv, err := insertChatInvite(ctx, tx, workspaceID, caller, "text")
	if err != nil {
		return ChatInvite{}, err
	}
	if err := texter.SendInvite(context.WithoutCancel(ctx), number, me.Name, inv.Link); err != nil {
		_ = tx.Rollback(ctx)
		var refused *partners.TextRefusedError
		if errors.As(err, &refused) && refused.Code == partners.TwilioUnsubscribed {
			if _, err := s.pool.Exec(ctx, `INSERT INTO chat_text_stops (phone_sha256) VALUES ($1) ON CONFLICT DO NOTHING`, digest); err != nil {
				return ChatInvite{}, fmt.Errorf("economy: chat invites: %w", err)
			}
		}
		return ChatInvite{}, ErrChatInviteNotTexted
	}
	return inv, tx.Commit(ctx)
}

// chatInviteRow is a live link's sender, or ErrChatInviteGone: used, expired or no link at all. Inside a transaction
// it holds the link until the transaction ends.
func chatInviteRow(ctx context.Context, q pgxDB, token string) (id, inviter, workspaceID string, expires time.Time, err error) {
	if !chatInviteToken.MatchString(token) {
		return "", "", "", time.Time{}, ErrChatInviteGone
	}
	err = q.QueryRow(ctx, `SELECT id, inviter_id, workspace_id, expires_at FROM chat_invites
		WHERE token_sha256 = $1 AND used_at IS NULL AND expires_at > now() FOR UPDATE`,
		personInviteDigest(token)).Scan(&id, &inviter, &workspaceID, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", time.Time{}, ErrChatInviteGone
	}
	if err != nil {
		return "", "", "", time.Time{}, fmt.Errorf("economy: chat invites: %w", err)
	}
	if checked, err := chatIdentityChecked(ctx, q, inviter); err != nil || !checked {
		return "", "", "", time.Time{}, errors.Join(err, ErrChatInviteGone)
	}
	return id, inviter, workspaceID, expires, nil
}

// ChatInviteFor is what the link token shows whoever opens it, signed in or not.
func (s *DualTokenStore) ChatInviteFor(ctx context.Context, token string) (ChatInviteView, error) {
	_, inviter, _, expires, err := chatInviteRow(ctx, s.pool, token)
	if err != nil {
		return ChatInviteView{}, err
	}
	p, err := s.ChatProfile(ctx, inviter)
	if err != nil {
		return ChatInviteView{}, errors.Join(err, ErrChatInviteGone)
	}
	return ChatInviteView{Name: p.Name, ExpiresAt: expires}, nil
}

// UseChatInvite uses the link token for caller, once they have a handle and a passed identity check: it makes them
// and its sender contacts and answers the sender. A link the two of them can't use (one blocked the other) answers
// ErrChatInviteGone and stays as it was, as does one whose sender declined caller's ask.
func (s *DualTokenStore) UseChatInvite(ctx context.Context, caller, token string) (ChatPerson, error) {
	if err := s.chatInviter(ctx, caller); err != nil {
		return ChatPerson{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ChatPerson{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	id, inviter, workspaceID, _, err := chatInviteRow(ctx, tx, token)
	if err != nil {
		return ChatPerson{}, err
	}
	if inviter == caller {
		return ChatPerson{}, ErrChatInviteOwn
	}
	if err := lockChatPair(ctx, tx, caller, inviter); err != nil {
		return ChatPerson{}, fmt.Errorf("economy: chat invites: %w", err)
	}
	if blocked, err := chatBlocked(ctx, tx, caller, inviter); err != nil || blocked {
		return ChatPerson{}, errors.Join(err, ErrChatInviteGone)
	}
	var declined bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat_contacts
		WHERE asker_id = $1 AND asked_id = $2 AND status = 'declined')`, caller, inviter).Scan(&declined); err != nil || declined {
		return ChatPerson{}, errors.Join(err, ErrChatInviteGone) // the sender said no to caller: a link never overturns it
	}
	tag, err := tx.Exec(ctx, `UPDATE chat_contacts SET status = 'accepted', answered_at = now()
		WHERE (asker_id = $1 AND asked_id = $2) OR (asker_id = $2 AND asked_id = $1)`, inviter, caller)
	if err == nil && tag.RowsAffected() == 0 {
		_, err = tx.Exec(ctx, `INSERT INTO chat_contacts (asker_id, asked_id, workspace_id, status, answered_at)
			VALUES ($1, $2, $3, 'accepted', now())`, inviter, caller, workspaceID)
	}
	if err == nil {
		_, err = tx.Exec(ctx, `UPDATE chat_invites SET used_at = now(), used_by = $2 WHERE id = $1`, id, caller)
	}
	if err != nil {
		return ChatPerson{}, fmt.Errorf("economy: chat invites: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return ChatPerson{}, err
	}
	p, err := s.ChatProfile(ctx, inviter)
	return p.ChatPerson, err
}
