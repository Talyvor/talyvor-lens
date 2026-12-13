package economy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/talyvor/lens/internal/nativepush"
)

// chat_push.go — B68.26: A PUSH FOR A NEW CHAT MESSAGE THAT CARRIES NO CONTENT.
//
// When the delivery service (chat_delivery.go) stores an application message, each member device that can read it is
// pushed once through the phone push path approvals use (nativepush): "New message", nothing else — no sender, no
// chat, no words. The phone then fetches and opens the message itself.
//
//   - A burst is one push: a device pushed is not pushed again until it fetches (push_pending_at), and the push is
//     collapsed on the phone as "chat" besides.
//   - No push to the sender's own devices, to a device with no token or with chat pushes off, to one that muted the
//     chat (the app names its muted chats by their opaque group id alone), or for someone the device's person blocked.
//   - Logs count only.

// chatPushMessage is the whole of a chat push.
var chatPushMessage = nativepush.Message{Body: "New message", Data: map[string]string{"type": "chat_message"}, Collapse: "chat"}

// ChatPushSettings is a chat device's push: whether it has a token and whether chat pushes are on.
type ChatPushSettings struct {
	Platform string `json:"platform"`
	HasToken bool   `json:"has_token"`
	On       bool   `json:"on"`
}

// SetChatDevicePush keeps token, on platform ("ios" or "android"; "" with no token removes it), as the push token of
// userID's live chat device deviceID, and turns its chat pushes off or on. A new token starts with no push pending.
func (s *DualTokenStore) SetChatDevicePush(ctx context.Context, userID, deviceID, platform, token string, off bool) (ChatPushSettings, error) {
	if token == "" {
		platform = ""
	} else if !nativepush.ValidToken(platform, token) {
		return ChatPushSettings{}, fmt.Errorf("%w: a push token is an iPhone's (\"ios\") or an Android phone's (\"android\")", ErrChatDeliveryInvalid)
	}
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil { // B50.73: only the device itself
		return ChatPushSettings{}, err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE chat_devices SET push_platform = $3, push_token = $4, push_off = $5,
		push_pending_at = CASE WHEN push_token = $4 THEN push_pending_at END
		WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL`, deviceID, userID, platform, token, off)
	if err != nil {
		return ChatPushSettings{}, fmt.Errorf("economy: chat push: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ChatPushSettings{}, ErrChatDeviceNotFound
	}
	return ChatPushSettings{Platform: platform, HasToken: token != "", On: !off}, nil
}

// SetChatMutedGroups makes groups, by their MLS group id, the chats userID's live device deviceID muted, in place of
// the ones before; a group it is no member of is left out. It answers how many are muted.
func (s *DualTokenStore) SetChatMutedGroups(ctx context.Context, userID, deviceID string, groups [][]byte) (int, error) {
	if err := s.liveChatDevice(ctx, userID, deviceID); err != nil {
		return 0, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM chat_muted_groups WHERE device_id = $1`, deviceID); err != nil {
		return 0, fmt.Errorf("economy: chat push: %w", err)
	}
	tag, err := tx.Exec(ctx, `INSERT INTO chat_muted_groups (device_id, group_id)
		SELECT $1, g FROM unnest($2::bytea[]) AS g
		WHERE EXISTS (SELECT 1 FROM chat_group_members m WHERE m.group_id = g AND m.device_id = $1 AND m.left_epoch IS NULL)
		ON CONFLICT DO NOTHING`, deviceID, groups)
	if err != nil {
		return 0, fmt.Errorf("economy: chat push: %w", err)
	}
	return int(tag.RowsAffected()), tx.Commit(ctx)
}

// chatPushSeen says deviceID fetched: the next message pushes it again.
func (s *DualTokenStore) chatPushSeen(ctx context.Context, deviceID string) {
	if _, err := s.pool.Exec(ctx, `UPDATE chat_devices SET push_pending_at = NULL WHERE id = $1 AND push_pending_at IS NOT NULL`, deviceID); err != nil {
		slog.Warn("chat push: clear", slog.String("err", err.Error()))
	}
}

// pushChatMessage marks, for an application message senderUserID's device stored in groupID, each member device to
// push that has none pending, and pushes them in the background.
func (s *DualTokenStore) pushChatMessage(ctx context.Context, groupID []byte, senderUserID string) {
	if s.nativePusher == nil {
		return
	}
	rows, err := s.pool.Query(ctx, `UPDATE chat_devices d SET push_pending_at = now()
		FROM chat_group_members m
		WHERE m.group_id = $1 AND m.left_epoch IS NULL AND m.device_id = d.id
		  AND d.user_id <> $2 AND d.revoked_at IS NULL AND d.push_token <> '' AND NOT d.push_off AND d.push_pending_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM chat_muted_groups g WHERE g.device_id = d.id AND g.group_id = $1)
		  AND NOT EXISTS (SELECT 1 FROM chat_blocks b WHERE b.blocker_id = d.user_id AND b.blocked_id = $2)
		RETURNING d.id, d.push_platform, d.push_token`, groupID, senderUserID)
	if err != nil {
		slog.Warn("chat push: devices", slog.String("err", err.Error()))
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
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	go func() {
		defer cancel()
		failed := 0
		for _, d := range devices {
			err := s.nativePusher.Send(ctx, d[1], d[2], chatPushMessage)
			switch {
			case errors.Is(err, nativepush.ErrGone):
				_, _ = s.pool.Exec(ctx, `UPDATE chat_devices SET push_token = '', push_platform = '' WHERE id = $1 AND push_token = $2`, d[0], d[2])
				failed++
			case err != nil:
				failed++
			}
		}
		slog.Info("chat push: sent", "devices", len(devices)-failed, "failed", failed)
	}()
}
