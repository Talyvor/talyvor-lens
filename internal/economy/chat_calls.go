package economy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/calls"
	"github.com/talyvor/lens/internal/nativepush"
)

// chat_calls.go — B68.49: CALLS IN TALYVOR CHAT, ONLY FOR A CHAT'S MEMBER DEVICES.
//
// A member device of a chat (a live member of its MLS group, chat_delivery.go) starts a call; each other member
// device may join it while it rings, and once anyone has, until it ends. Lens hands each a LiveKit token for the
// call's one room (internal/calls) and no one else gets one.
//
//   - Someone who blocked the caller is not rung, and a call with no one left to ring is refused (B68.23).
//   - Each callee device that has a ring token is rung once (nativepush.Senders.Ring): "call" and the call's id.
//   - The record keeps only the chat's opaque id, the start, the end and whether it was answered; logs count only.

var (
	// ErrChatCallRefused is a call to a chat in which everyone else blocked the caller.
	ErrChatCallRefused = errors.New("economy: no one in this chat can take your call")
	// ErrChatCallOver is a call that ended, or rang out with no one answering.
	ErrChatCallOver = errors.New("economy: this call has ended")
)

// ChatCall is a call's record: all Lens keeps of it.
type ChatCall struct {
	ID        string     `json:"call_id"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at"` // a call that rang out ended when it stopped ringing
	Answered  bool       `json:"answered"`
}

// ChatCallRinger rings one device for a call (nativepush.Senders); it is handed the call's id and nothing else.
type ChatCallRinger interface {
	Ring(ctx context.Context, platform, token, callID string) error
}

// SetCallRinger turns on ringing for calls; nil turns it off.
func (s *DualTokenStore) SetCallRinger(r ChatCallRinger) { s.callRinger = r }

// SetChatDeviceVoIP keeps token, an iPhone's PushKit VoIP token, as the token userID's live chat device deviceID is
// rung on; "" removes it.
func (s *DualTokenStore) SetChatDeviceVoIP(ctx context.Context, userID, deviceID, token string) error {
	if token != "" && !nativepush.ValidToken("ios", token) {
		return fmt.Errorf("%w: a VoIP token is an iPhone's PushKit token, hex", ErrChatDeliveryInvalid)
	}
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil { // B50.73: only the device itself
		return err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE chat_devices SET voip_token = $3 WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL`,
		deviceID, userID, token)
	if err != nil {
		return fmt.Errorf("economy: chat calls: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrChatDeviceNotFound
	}
	return nil
}

// scanChatCall reads a call's id, start, end and whether it was answered. A query reading one ends a call that rang
// out unanswered at the end of its ringing (calls.JoinWindow, in seconds, as a parameter).
func scanChatCall(row pgx.Row) (ChatCall, error) {
	var c ChatCall
	err := row.Scan(&c.ID, &c.StartedAt, &c.EndedAt, &c.Answered)
	return c, err
}

// StartChatCall starts a call in groupID from userID's live device deviceID, a member of it, and rings the others.
func (s *DualTokenStore) StartChatCall(ctx context.Context, userID, deviceID string, groupID []byte) (ChatCall, error) {
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil {
		return ChatCall{}, err
	}
	var member bool
	var callable int
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat_group_members m WHERE m.group_id = $1 AND m.device_id = $2 AND m.left_epoch IS NULL),
		(SELECT count(DISTINCT d.user_id) FROM chat_group_members m JOIN chat_devices d ON d.id = m.device_id
		 WHERE m.group_id = $1 AND m.left_epoch IS NULL AND d.revoked_at IS NULL AND d.user_id <> $3
		   AND NOT EXISTS (SELECT 1 FROM chat_blocks b WHERE b.blocker_id = d.user_id AND b.blocked_id = $3))`,
		groupID, deviceID, userID).Scan(&member, &callable); err != nil {
		return ChatCall{}, fmt.Errorf("economy: chat calls: %w", err)
	}
	if !member {
		return ChatCall{}, ErrChatNotMember
	}
	if callable == 0 {
		return ChatCall{}, ErrChatCallRefused
	}
	id, err := randomID("ccall_")
	if err != nil {
		return ChatCall{}, err
	}
	var c ChatCall
	if err := s.pool.QueryRow(ctx, `INSERT INTO chat_calls (id, group_id) VALUES ($1, $2) RETURNING id, started_at, answered`,
		id, groupID).Scan(&c.ID, &c.StartedAt, &c.Answered); err != nil {
		return ChatCall{}, fmt.Errorf("economy: chat calls: %w", err)
	}
	s.ringChatCall(ctx, groupID, userID, c.ID)
	return c, nil
}

// JoinChatCall lets userID's live device deviceID, a member of the call's chat, join callID: while it rings, or once
// answered until it ends. The call is answered from then on. The device that started the call joins with the token
// it was given then.
func (s *DualTokenStore) JoinChatCall(ctx context.Context, userID, deviceID, callID string) (ChatCall, error) {
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil {
		return ChatCall{}, err
	}
	ring := calls.JoinWindow.Seconds()
	c, err := scanChatCall(s.pool.QueryRow(ctx, `SELECT c.id, c.started_at,
		COALESCE(c.ended_at, CASE WHEN NOT c.answered AND c.started_at < now() - make_interval(secs => $3)
			THEN c.started_at + make_interval(secs => $3) END), c.answered
		FROM chat_calls c
		WHERE c.id = $1 AND EXISTS (SELECT 1 FROM chat_group_members m WHERE m.group_id = c.group_id AND m.device_id = $2 AND m.left_epoch IS NULL)`,
		callID, deviceID, ring))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ChatCall{}, ErrChatNotMember
	case err != nil:
		return ChatCall{}, fmt.Errorf("economy: chat calls: %w", err)
	case c.EndedAt != nil:
		return ChatCall{}, ErrChatCallOver
	}
	tag, err := s.pool.Exec(ctx, `UPDATE chat_calls SET answered = true
		WHERE id = $1 AND ended_at IS NULL AND (answered OR started_at >= now() - make_interval(secs => $2))`, callID, ring)
	if err != nil {
		return ChatCall{}, fmt.Errorf("economy: chat calls: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ChatCall{}, ErrChatCallOver
	}
	c.Answered = true
	return c, nil
}

// EndChatCall ends callID for every device, from userID's live device deviceID, a member of the call's chat; a call
// that already ended keeps its end.
func (s *DualTokenStore) EndChatCall(ctx context.Context, userID, deviceID, callID string) (ChatCall, error) {
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil {
		return ChatCall{}, err
	}
	var c ChatCall
	err := s.pool.QueryRow(ctx, `UPDATE chat_calls c SET ended_at = COALESCE(c.ended_at, now())
		WHERE c.id = $1 AND EXISTS (SELECT 1 FROM chat_group_members m WHERE m.group_id = c.group_id AND m.device_id = $2 AND m.left_epoch IS NULL)
		RETURNING c.id, c.started_at, c.ended_at, c.answered`, callID, deviceID).Scan(&c.ID, &c.StartedAt, &c.EndedAt, &c.Answered)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ChatCall{}, ErrChatNotMember
	case err != nil:
		return ChatCall{}, fmt.Errorf("economy: chat calls: %w", err)
	}
	return c, nil
}

// ChatCalls is groupID's last 100 calls, newest first, for userID's live device deviceID, a member of it.
func (s *DualTokenStore) ChatCalls(ctx context.Context, userID, deviceID string, groupID []byte) ([]ChatCall, error) {
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil {
		return nil, err
	}
	var member bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat_group_members m WHERE m.group_id = $1 AND m.device_id = $2 AND m.left_epoch IS NULL)`, groupID, deviceID).Scan(&member); err != nil {
		return nil, fmt.Errorf("economy: chat calls: %w", err)
	}
	if !member {
		return nil, ErrChatNotMember
	}
	rows, err := s.pool.Query(ctx, `SELECT c.id, c.started_at,
		COALESCE(c.ended_at, CASE WHEN NOT c.answered AND c.started_at < now() - make_interval(secs => $2)
			THEN c.started_at + make_interval(secs => $2) END), c.answered
		FROM chat_calls c
		WHERE c.group_id = $1 ORDER BY c.started_at DESC, c.id LIMIT 100`, groupID, calls.JoinWindow.Seconds())
	if err != nil {
		return nil, fmt.Errorf("economy: chat calls: %w", err)
	}
	defer rows.Close()
	out := []ChatCall{}
	for rows.Next() {
		c, err := scanChatCall(rows)
		if err != nil {
			return nil, fmt.Errorf("economy: chat calls: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ringChatCall rings, in the background, each live member device of groupID that is not callerUserID's, whose person
// did not block the caller and that has a ring token: an iPhone's VoIP token, or an Android phone's push token.
func (s *DualTokenStore) ringChatCall(ctx context.Context, groupID []byte, callerUserID, callID string) {
	if s.callRinger == nil {
		return
	}
	rows, err := s.pool.Query(ctx, `SELECT d.id,
		CASE WHEN d.voip_token <> '' THEN 'ios' ELSE 'android' END,
		CASE WHEN d.voip_token <> '' THEN d.voip_token ELSE d.push_token END
		FROM chat_group_members m JOIN chat_devices d ON d.id = m.device_id
		WHERE m.group_id = $1 AND m.left_epoch IS NULL AND d.revoked_at IS NULL AND d.user_id <> $2
		  AND (d.voip_token <> '' OR (d.push_platform = 'android' AND d.push_token <> ''))
		  AND NOT EXISTS (SELECT 1 FROM chat_blocks b WHERE b.blocker_id = d.user_id AND b.blocked_id = $2)`, groupID, callerUserID)
	if err != nil {
		slog.Warn("chat calls: devices", slog.String("err", err.Error()))
		return
	}
	var devices [][3]string
	for rows.Next() {
		var d [3]string
		if rows.Scan(&d[0], &d[1], &d[2]) == nil {
			devices = append(devices, d)
		}
	}
	rows.Close()
	if len(devices) == 0 {
		slog.Info("chat calls: rung", "devices", 0, "failed", 0)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), calls.JoinWindow)
	go func() {
		defer cancel()
		failed := 0
		for _, d := range devices {
			err := s.callRinger.Ring(ctx, d[1], d[2], callID)
			switch {
			case errors.Is(err, nativepush.ErrGone) && d[1] == "ios":
				_, _ = s.pool.Exec(ctx, `UPDATE chat_devices SET voip_token = '' WHERE id = $1 AND voip_token = $2`, d[0], d[2])
				failed++
			case errors.Is(err, nativepush.ErrGone):
				_, _ = s.pool.Exec(ctx, `UPDATE chat_devices SET push_token = '', push_platform = '' WHERE id = $1 AND push_token = $2`, d[0], d[2])
				failed++
			case err != nil:
				failed++
			}
		}
		slog.Info("chat calls: rung", "devices", len(devices)-failed, "failed", failed)
	}()
}
