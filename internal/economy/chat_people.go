package economy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/talyvor/lens/internal/workspace"
)

// chat_people.go — B68.23: PEOPLE ON TALYVOR: HANDLES, FINDING SOMEONE, CONTACTS AND BLOCKING (Talyvor Chat Phase 2).
//
// A person (the user their session names) takes a handle — 3 to 30 letters a to z, digits, dots and underscores,
// unique, refused when it reads like one already held or is kept for Talyvor, changed at most once a month — and the
// name others see. Someone finds them by the exact handle (which their code carries, B68.32), or by one phone number
// at a time, compared by its SHA-256, when they said yes to being found by it (B61.32), and is answered only that name, the handle and "Identity checked": never an
// email, a phone number, an account, a balance or an agent. Only a person whose identity check stands (today's rule
// for who uses Talyvor: a checked adult) is found, and every find counts against the caller's limit an hour.
//
// Contacts are asked, by a person whose identity check stands, then accepted or declined; asking someone who asked you
// accepts. A block, either way, ends the
// pair's contact, hides each from the other's search and refuses a new ask; what the blocked person sends in a chat no
// longer reaches the one who blocked them (FetchChatMessages). mayChat — whose devices a person may claim and add to a
// chat — is their own, and an accepted contact with no block either way.

var (
	// ErrChatHandle is a handle or a name that may not be taken as written.
	ErrChatHandle = errors.New("economy: chat handle")
	// ErrChatHandleTaken is a handle another person holds, or one that reads like it.
	ErrChatHandleTaken = errors.New("economy: that handle is taken: choose another")
	// ErrChatHandleTooSoon is a second change of handle within a month.
	ErrChatHandleTooSoon = errors.New("economy: a handle is changed at most once a month")
	// ErrChatProfileNeeded is a person with no handle yet doing what needs one.
	ErrChatProfileNeeded = errors.New("economy: take a handle first")
	// ErrChatIdentityNeeded is a person whose identity check has not passed asking someone to be their contact.
	ErrChatIdentityNeeded = errors.New("economy: confirm who you are before you ask someone to be your contact")
	// ErrChatContactNotFound is no request from that person waiting for the caller's answer.
	ErrChatContactNotFound = errors.New("economy: no request from that person is waiting for you")
	// ErrChatFindBusy is a person who looked up as many people as they may this hour.
	ErrChatFindBusy = errors.New("economy: too many people looked up this hour: wait a while")
	// ErrChatFindQuery is a find with neither a handle nor one phone number.
	ErrChatFindQuery = errors.New("economy: find someone by their handle or one phone number")
)

const (
	chatHandleMin, chatHandleMax = 3, 30
	chatNameMax                  = 40
	chatProfilePrefix            = "cp_"
)

// ChatPerson is all anyone sees of another person: the name they chose, their handle, and whether their identity
// check stands. ID is how the apps name them to the contact, block and key directory routes.
type ChatPerson struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Handle          string `json:"handle"`
	IdentityChecked bool   `json:"identity_checked"`
}

// ChatProfile is a person's own handle and name, as they see them.
type ChatProfile struct {
	ChatPerson
	// HandleChangeableAt is when the handle may next be changed.
	HandleChangeableAt time.Time `json:"handle_changeable_at"`
}

// ChatProfileChange changes a person's handle or name; a nil field is left as it is. Taking the first handle needs both.
type ChatProfileChange struct {
	Handle *string `json:"handle"`
	Name   *string `json:"name"`
}

// ChatContacts is a person's contacts, the asks waiting for their answer, those they made still unanswered, and whom
// they blocked. A declined ask stays in Asked for its asker, so a decline says nothing to them.
type ChatContacts struct {
	Contacts []ChatPerson `json:"contacts"`
	AskedMe  []ChatPerson `json:"asked_me"`
	Asked    []ChatPerson `json:"asked"`
	Blocked  []ChatPerson `json:"blocked"`
}

// ChatHandleFor checks raw as a handle and answers it as it is kept, lower-case, with its folded key.
func ChatHandleFor(raw string) (handle, key string, err error) {
	handle = strings.TrimPrefix(strings.TrimSpace(raw), "@")
	bad := func(msg string) (string, string, error) { return "", "", fmt.Errorf("%w: %s", ErrChatHandle, msg) }
	for _, r := range handle {
		if r > unicode.MaxASCII {
			return bad("a handle uses only the letters a to z, digits, dots and underscores; letters from other alphabets are refused, as they can look like these")
		}
	}
	handle = strings.ToLower(handle)
	switch {
	case len(handle) < chatHandleMin || len(handle) > chatHandleMax:
		return bad("a handle is 3 to 30 characters")
	case strings.Trim(handle, "abcdefghijklmnopqrstuvwxyz0123456789._") != "":
		return bad("a handle uses only the letters a to z, digits, dots and underscores")
	case !personNameShape.MatchString(handle):
		return bad("a handle starts and ends with a letter or a digit, and never has two dots or underscores together")
	}
	key = nameKey(handle)
	if reservedPersonNames[key] || strings.Contains(key, "talyvor") {
		return bad("that handle is kept for Talyvor")
	}
	return handle, key, nil
}

// chatName checks raw as the name a person shows: 1 to 40 characters, no control characters.
func chatName(raw string) (string, error) {
	name := strings.Join(strings.Fields(raw), " ")
	if n := utf8.RuneCountInString(name); n == 0 || n > chatNameMax {
		return "", fmt.Errorf("%w: a name is 1 to %d characters", ErrChatHandle, chatNameMax)
	}
	for _, r := range name {
		if unicode.IsControl(r) || !utf8.ValidRune(r) {
			return "", fmt.Errorf("%w: a name has no control characters", ErrChatHandle)
		}
	}
	return name, nil
}

// ChatPhoneDigest is what a phone number is compared by: the SHA-256 of its international form (E.164), hex. The
// apps send it in place of the number; raw is "" when it is no phone number.
func ChatPhoneDigest(raw string) string {
	p := personPhone(raw)
	if p == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(p))
	return hex.EncodeToString(sum[:])
}

// chatIdentityChecked reports whether userID's account has a passed identity check that stands.
func chatIdentityChecked(ctx context.Context, q pgxDB, userID string) (bool, error) {
	name, err := verifiedPersonName(ctx, q, userID, "")
	return name != "", err
}

// chatBlocked reports whether a or b blocked the other.
func chatBlocked(ctx context.Context, q pgxDB, a, b string) (bool, error) {
	var blocked bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat_blocks
		WHERE (blocker_id = $1 AND blocked_id = $2) OR (blocker_id = $2 AND blocked_id = $1))`, a, b).Scan(&blocked)
	if err != nil {
		return false, fmt.Errorf("economy: chat people: %w", err)
	}
	return blocked, nil
}

// mayChat reports whether caller may read target's devices, claim their key packages and add them to a chat: their
// own, or an accepted contact neither of them blocked.
func mayChat(ctx context.Context, q pgxDB, caller, target string) (bool, error) {
	if caller == "" || target == "" {
		return false, nil
	}
	if caller == target {
		return true, nil
	}
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat_contacts WHERE status = 'accepted'
			AND ((asker_id = $1 AND asked_id = $2) OR (asker_id = $2 AND asked_id = $1)))
		AND NOT EXISTS (SELECT 1 FROM chat_blocks WHERE (blocker_id = $1 AND blocked_id = $2) OR (blocker_id = $2 AND blocked_id = $1))`,
		caller, target).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("economy: chat people: %w", err)
	}
	return ok, nil
}

// chatTargetUser is the user ref names: a person's id (cp_…) as the apps hold it, or else ref itself.
func chatTargetUser(ctx context.Context, q pgxDB, ref string) (string, error) {
	if !strings.HasPrefix(ref, chatProfilePrefix) {
		return ref, nil
	}
	var user string
	err := q.QueryRow(ctx, `SELECT user_id FROM chat_profiles WHERE id = $1`, ref).Scan(&user)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("economy: chat people: %w", err)
	}
	return user, nil
}

type chatUserKey struct{}

// WithChatUser carries the person a session names, as the chat routes know them, to the money calls that read their
// contacts (B68.78): paying a contact by their chat id, and a statement naming one.
func WithChatUser(ctx context.Context, user string) context.Context {
	return context.WithValue(ctx, chatUserKey{}, user)
}

func chatUserFrom(ctx context.Context) string {
	user, _ := ctx.Value(chatUserKey{}).(string)
	return user
}

// chatContactUser is the user the person id ref names when they are caller's accepted contact and neither blocked the
// other (mayChat), or "" for anyone else, caller included (B68.78).
func chatContactUser(ctx context.Context, q pgxDB, caller, ref string) (string, error) {
	if caller == "" || !strings.HasPrefix(ref, chatProfilePrefix) {
		return "", nil
	}
	user, err := chatTargetUser(ctx, q, ref)
	if err != nil || user == "" || user == caller {
		return "", err
	}
	if ok, err := mayChat(ctx, q, caller, user); err != nil || !ok {
		return "", err
	}
	return user, nil
}

// chatPeople reads the profiles query selects (chatProfileColumns), in its order, each with whether its identity check
// stands.
func chatPeople(ctx context.Context, q pgxDB, query string, args ...any) ([]ChatPerson, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("economy: chat people: %w", err)
	}
	out, users := []ChatPerson{}, []string{}
	for rows.Next() {
		var p ChatPerson
		var user string
		if err := rows.Scan(&p.ID, &user, &p.Name, &p.Handle); err != nil {
			rows.Close()
			return nil, err
		}
		out, users = append(out, p), append(users, user)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].IdentityChecked, err = chatIdentityChecked(ctx, q, users[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

const chatProfileColumns = `p.id, p.user_id, p.name, p.handle`

// ChatProfile reads userID's own handle and name; ErrChatProfileNeeded when they have none.
func (s *DualTokenStore) ChatProfile(ctx context.Context, userID string) (ChatProfile, error) {
	var out ChatProfile
	var user string
	var changed time.Time
	err := s.pool.QueryRow(ctx, `SELECT `+chatProfileColumns+`, p.handle_changed_at FROM chat_profiles p WHERE p.user_id = $1`, userID).
		Scan(&out.ID, &user, &out.Name, &out.Handle, &changed)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrChatProfileNeeded
	}
	if err != nil {
		return out, fmt.Errorf("economy: chat people: %w", err)
	}
	out.HandleChangeableAt = changed.AddDate(0, 1, 0)
	out.IdentityChecked, err = chatIdentityChecked(ctx, s.pool, userID)
	return out, err
}

// SetChatProfile takes or changes userID's handle and name, signed in to workspaceID.
func (s *DualTokenStore) SetChatProfile(ctx context.Context, workspaceID, userID string, ch ChatProfileChange) (ChatProfile, error) {
	var handle, key, name string
	var err error
	if ch.Handle != nil {
		if handle, key, err = ChatHandleFor(*ch.Handle); err != nil {
			return ChatProfile{}, err
		}
	}
	if ch.Name != nil {
		if name, err = chatName(*ch.Name); err != nil {
			return ChatProfile{}, err
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ChatProfile{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var heldHandle string
	var changed time.Time
	err = tx.QueryRow(ctx, `SELECT handle, handle_changed_at FROM chat_profiles WHERE user_id = $1 FOR UPDATE`, userID).Scan(&heldHandle, &changed)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if handle == "" || name == "" {
			return ChatProfile{}, fmt.Errorf("%w: choose a handle and the name others see", ErrChatHandle)
		}
		id, err := randomID(chatProfilePrefix)
		if err != nil {
			return ChatProfile{}, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO chat_profiles (id, user_id, workspace_id, handle, handle_key, name) VALUES ($1, $2, $3, $4, $5, $6)`,
			id, userID, workspaceID, handle, key, name)
		if err != nil {
			return ChatProfile{}, chatHandleErr(err)
		}
	case err != nil:
		return ChatProfile{}, fmt.Errorf("economy: chat people: %w", err)
	default:
		if handle != "" && handle != heldHandle {
			if next := changed.AddDate(0, 1, 0); time.Now().Before(next) {
				return ChatProfile{}, fmt.Errorf("%w: yours can change again on %s", ErrChatHandleTooSoon, next.UTC().Format("2 January 2006"))
			}
			if _, err := tx.Exec(ctx, `UPDATE chat_profiles SET handle = $2, handle_key = $3, handle_changed_at = now(), updated_at = now()
				WHERE user_id = $1`, userID, handle, key); err != nil {
				return ChatProfile{}, chatHandleErr(err)
			}
		}
		if name != "" {
			if _, err := tx.Exec(ctx, `UPDATE chat_profiles SET name = $2, updated_at = now() WHERE user_id = $1`, userID, name); err != nil {
				return ChatProfile{}, fmt.Errorf("economy: chat people: %w", err)
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return ChatProfile{}, chatHandleErr(err)
	}
	return s.ChatProfile(ctx, userID)
}

// chatHandleErr is ErrChatHandleTaken for a handle, or a look-alike, another person holds.
func chatHandleErr(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrChatHandleTaken
	}
	return fmt.Errorf("economy: chat people: %w", err)
}

// countChatFind records one find by userID, or refuses it when they made their limit in the last hour.
func (s *DualTokenStore) countChatFind(ctx context.Context, workspaceID, userID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('chat_people_finds:' || $1, 0))`, userID); err != nil {
		return fmt.Errorf("economy: chat people: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM chat_people_finds WHERE user_id = $1 AND found_at < now() - interval '1 hour'`, userID); err != nil {
		return fmt.Errorf("economy: chat people: %w", err)
	}
	var recent int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM chat_people_finds WHERE user_id = $1`, userID).Scan(&recent); err != nil {
		return fmt.Errorf("economy: chat people: %w", err)
	}
	if recent >= s.lookupsPerHour() {
		return ErrChatFindBusy
	}
	if _, err := tx.Exec(ctx, `INSERT INTO chat_people_finds (user_id, workspace_id) VALUES ($1, $2)`, userID, workspaceID); err != nil {
		return fmt.Errorf("economy: chat people: %w", err)
	}
	return tx.Commit(ctx)
}

// FindChatPeople finds, for caller signed in to workspaceID, the person holding handle exactly, or the people holding
// the phone number whose digest (ChatPhoneDigest) is phoneDigest: only those whose identity check stands, and never
// one either of them blocked. Nobody is ErrChatPersonNotFound, answered in the same time as someone.
func (s *DualTokenStore) FindChatPeople(ctx context.Context, workspaceID, caller, handle, phoneDigest string) ([]ChatPerson, error) {
	if (handle == "") == (phoneDigest == "") {
		return nil, ErrChatFindQuery
	}
	if err := s.countChatFind(ctx, workspaceID, caller); err != nil {
		return nil, err
	}
	floor := time.Now().Add(personFindFloor)
	defer func() { time.Sleep(time.Until(floor)) }()

	var users []string
	if handle != "" {
		h, _, err := ChatHandleFor(handle)
		if err != nil {
			return nil, ErrChatPersonNotFound
		}
		var user string
		err = s.pool.QueryRow(ctx, `SELECT user_id FROM chat_profiles WHERE handle = $1`, h).Scan(&user)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("economy: chat people: %w", err)
		}
		if user != "" {
			users = append(users, user)
		}
	} else {
		digest, err := hex.DecodeString(phoneDigest)
		if err != nil || len(digest) != sha256.Size {
			return nil, ErrChatFindQuery
		}
		// Only a person who said yes to being found by their number (B61.32's switch, people_found.by_phone).
		var stored string
		err = s.pool.QueryRow(ctx, `SELECT pe.identity FROM people pe JOIN people_found f ON f.person_id = pe.id
			WHERE sha256(pe.phone::bytea) = $1 AND f.by_phone AND pe.deleted_at IS NULL`, digest).Scan(&stored)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("economy: chat people: %w", err)
		}
		if stored != "" {
			identity := workspace.IdentityFromStored(stored)
			rows, err := s.pool.Query(ctx, `SELECT $1::text UNION ALL (SELECT workspace_id FROM person_accounts WHERE person_key = $2 ORDER BY opened_at)`,
				workspace.FirstAccountID(identity), workspace.PersonKey(identity))
			if err != nil {
				return nil, fmt.Errorf("economy: chat people: %w", err)
			}
			users, err = pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return nil, fmt.Errorf("economy: chat people: %w", err)
			}
		}
	}
	// users is the person's accounts, the first first; one profile is answered, so a number never links them.
	found, err := chatPeople(ctx, s.pool, `SELECT `+chatProfileColumns+` FROM chat_profiles p
		WHERE p.user_id = ANY($1) AND NOT EXISTS (SELECT 1 FROM chat_blocks b
			WHERE (b.blocker_id = p.user_id AND b.blocked_id = $2) OR (b.blocker_id = $2 AND b.blocked_id = p.user_id))
		ORDER BY array_position($1, p.user_id), p.id`, users, caller)
	if err != nil {
		return nil, err
	}
	for _, p := range found {
		if p.IdentityChecked {
			return []ChatPerson{p}, nil
		}
	}
	return nil, ErrChatPersonNotFound
}

// chatPersonFor resolves the person id ref for caller to their user: someone with a handle and a standing identity
// check whom neither blocked; ErrChatPersonNotFound otherwise, as for nobody.
func chatPersonFor(ctx context.Context, q pgxDB, caller, ref string) (string, error) {
	if !strings.HasPrefix(ref, chatProfilePrefix) {
		return "", ErrChatPersonNotFound
	}
	user, err := chatTargetUser(ctx, q, ref)
	if err != nil || user == "" || user == caller {
		return "", errors.Join(err, ErrChatPersonNotFound)
	}
	if blocked, err := chatBlocked(ctx, q, caller, user); err != nil || blocked {
		return "", errors.Join(err, ErrChatPersonNotFound)
	}
	if checked, err := chatIdentityChecked(ctx, q, user); err != nil || !checked {
		return "", errors.Join(err, ErrChatPersonNotFound)
	}
	return user, nil
}

// lockChatPair holds the pair a and b's lock until tx ends: one change to their contact or block at a time.
func lockChatPair(ctx context.Context, tx pgx.Tx, a, b string) error {
	if a > b {
		a, b = b, a
	}
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('chat_pair:' || $1 || ':' || $2, 0))`, a, b)
	return err
}

// AskChatContact asks the person ref to be caller's contact, or accepts when they asked caller first; it answers where
// the pair stands as caller may see it: "asked" or "accepted".
func (s *DualTokenStore) AskChatContact(ctx context.Context, workspaceID, caller, ref string) (string, error) {
	if me, err := s.ChatProfile(ctx, caller); err != nil {
		return "", err
	} else if !me.IdentityChecked {
		return "", ErrChatIdentityNeeded
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	target, err := chatPersonFor(ctx, tx, caller, ref)
	if err != nil {
		return "", err
	}
	if err := lockChatPair(ctx, tx, caller, target); err != nil {
		return "", fmt.Errorf("economy: chat people: %w", err)
	}
	var asker, status string
	err = tx.QueryRow(ctx, `SELECT asker_id, status FROM chat_contacts
		WHERE (asker_id = $1 AND asked_id = $2) OR (asker_id = $2 AND asked_id = $1)`, caller, target).Scan(&asker, &status)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		_, err = tx.Exec(ctx, `INSERT INTO chat_contacts (asker_id, asked_id, workspace_id, status) VALUES ($1, $2, $3, 'asked')`,
			caller, target, workspaceID)
		status = "asked"
	case err != nil:
	case status == "accepted":
	case asker == caller:
		status = "asked" // a decline is not told to the asker
	default: // they asked caller: caller asking back accepts
		_, err = tx.Exec(ctx, `UPDATE chat_contacts SET status = 'accepted', answered_at = now() WHERE asker_id = $1 AND asked_id = $2`, target, caller)
		status = "accepted"
	}
	if err != nil {
		return "", fmt.Errorf("economy: chat people: %w", err)
	}
	return status, tx.Commit(ctx)
}

// AnswerChatContact accepts or declines the ask the person ref made of caller.
func (s *DualTokenStore) AnswerChatContact(ctx context.Context, caller, ref string, accept bool) error {
	target, err := chatTargetUser(ctx, s.pool, ref)
	if err != nil {
		return err
	}
	if target == "" || !strings.HasPrefix(ref, chatProfilePrefix) {
		return ErrChatContactNotFound
	}
	status := "declined"
	if accept {
		status = "accepted"
	}
	// A block ended the pair's row, so an ask from someone either blocked is no longer there to answer.
	tag, err := s.pool.Exec(ctx, `UPDATE chat_contacts SET status = $3, answered_at = now()
		WHERE asker_id = $1 AND asked_id = $2 AND status = 'asked'`, target, caller, status)
	if err != nil {
		return fmt.Errorf("economy: chat people: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrChatContactNotFound
	}
	return nil
}

// BlockChatPerson blocks the person ref for caller, signed in to workspaceID, and ends their contact or asks either
// way. Blocking someone already blocked changes nothing.
func (s *DualTokenStore) BlockChatPerson(ctx context.Context, workspaceID, caller, ref string) error {
	if !strings.HasPrefix(ref, chatProfilePrefix) {
		return ErrChatPersonNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	target, err := chatTargetUser(ctx, tx, ref)
	if err != nil {
		return err
	}
	if target == "" || target == caller {
		return ErrChatPersonNotFound
	}
	if err := lockChatPair(ctx, tx, caller, target); err != nil {
		return fmt.Errorf("economy: chat people: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO chat_blocks (blocker_id, blocked_id, workspace_id) VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING`, caller, target, workspaceID); err != nil {
		return fmt.Errorf("economy: chat people: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM chat_contacts WHERE (asker_id = $1 AND asked_id = $2) OR (asker_id = $2 AND asked_id = $1)`,
		caller, target); err != nil {
		return fmt.Errorf("economy: chat people: %w", err)
	}
	return tx.Commit(ctx)
}

// UnblockChatPerson lifts caller's block of the person ref; they are not contacts again until one asks.
func (s *DualTokenStore) UnblockChatPerson(ctx context.Context, caller, ref string) error {
	target, err := chatTargetUser(ctx, s.pool, ref)
	if err != nil {
		return err
	}
	if target == "" || !strings.HasPrefix(ref, chatProfilePrefix) {
		return ErrChatPersonNotFound
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM chat_blocks WHERE blocker_id = $1 AND blocked_id = $2`, caller, target); err != nil {
		return fmt.Errorf("economy: chat people: %w", err)
	}
	return nil
}

// ChatContacts reads caller's contacts, the asks waiting for them, the asks they made, and whom they blocked.
func (s *DualTokenStore) ChatContacts(ctx context.Context, caller string) (ChatContacts, error) {
	var out ChatContacts
	var err error
	if out.Contacts, err = chatPeople(ctx, s.pool, `SELECT `+chatProfileColumns+` FROM chat_contacts c
		JOIN chat_profiles p ON p.user_id = CASE WHEN c.asker_id = $1 THEN c.asked_id ELSE c.asker_id END
		WHERE c.status = 'accepted' AND (c.asker_id = $1 OR c.asked_id = $1) ORDER BY lower(p.name), p.id`, caller); err != nil {
		return out, err
	}
	if out.AskedMe, err = chatPeople(ctx, s.pool, `SELECT `+chatProfileColumns+` FROM chat_contacts c
		JOIN chat_profiles p ON p.user_id = c.asker_id WHERE c.asked_id = $1 AND c.status = 'asked' ORDER BY c.asked_at DESC, p.id`, caller); err != nil {
		return out, err
	}
	if out.Asked, err = chatPeople(ctx, s.pool, `SELECT `+chatProfileColumns+` FROM chat_contacts c
		JOIN chat_profiles p ON p.user_id = c.asked_id WHERE c.asker_id = $1 AND c.status <> 'accepted' ORDER BY c.asked_at DESC, p.id`, caller); err != nil {
		return out, err
	}
	if out.Blocked, err = chatPeople(ctx, s.pool, `SELECT `+chatProfileColumns+` FROM chat_blocks b
		JOIN chat_profiles p ON p.user_id = b.blocked_id WHERE b.blocker_id = $1 ORDER BY b.blocked_at DESC, p.id`, caller); err != nil {
		return out, err
	}
	return out, nil
}
