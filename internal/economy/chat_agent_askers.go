package economy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

// chat_agent_askers.go — B68.102: A GROUP'S ADMIN APPROVES AN AGENT ONCE AND PICKS WHO MAY ASK IT.
//
// Nick, 14 Dec 2026: "anyone can but the group admin shall approve", once per agent. Per agent per group Lens keeps who
// may ask it (chat_group_agent_askers): pending until an admin approves it, then everyone or only its owner.
//
//   - While pending or owner only, a line by anyone but its owner that names it asks nothing and costs nothing: the
//     agent posts one plain line saying only its owner can ask it here, at most once per asker an hour
//     (chatAgentAskNoticeEvery). Its owner's lines are asked as before, in every state.
//   - Only an admin of the group sets it, from their own live member device, as they change a role; an admin who owns
//     the agent picks it in the same step as adding it (AddChatAgent). It can be switched, or set back to pending, at
//     any time. Each change is a membership event the apps draw as a centred line.
//   - An agent added before this, or added again after it was removed, is pending.
//
// Who may ask decides only whether a turn is asked. What a turn may then do is B68.88's, unchanged: a member's turn is
// offered only the member tools, and money moves only on its owner's signed yes. Logs count only.

const (
	// ChatAgentAskEveryone lets everyone in the group ask the agent.
	ChatAgentAskEveryone = "everyone"
	// ChatAgentAskOwner lets only the agent's owner ask it.
	ChatAgentAskOwner = "owner"
	// ChatAgentAskPending is an agent no admin has approved yet: only its owner asks it.
	ChatAgentAskPending = "pending"

	// ChatAgentAskOwnerLine is what the agent posts to someone who asked it while only its owner may (owner, agent).
	ChatAgentAskOwnerLine = "Only %s can ask %s here."
	// ChatAgentAskPendingLine is the same while no admin has approved it (owner, agent).
	ChatAgentAskPendingLine = "Only %s can ask %s here until an admin of this group approves it."
	// chatAgentAskNoticeEvery is how often one asker is told at most, so the group isn't flooded.
	chatAgentAskNoticeEvery = time.Hour
)

func validChatAgentAsk(who string) bool {
	return who == ChatAgentAskEveryone || who == ChatAgentAskOwner || who == ChatAgentAskPending
}

// SetChatGroupAgentAsk sets who may ask agentID, one of groupID's people, to whoMayAsk (everyone, owner or pending), as
// userID's device deviceID, an admin's live member device: ErrChatNotAdmin for a member's, ErrChatNotMember for one
// not in the chat, ErrAgentNotFound for an agent not in it.
func (s *DualTokenStore) SetChatGroupAgentAsk(ctx context.Context, userID, deviceID string, groupID []byte, agentID, whoMayAsk string) error {
	if !validChatAgentAsk(whoMayAsk) {
		return fmt.Errorf("%w: who may ask an agent is everyone, owner or pending", ErrChatDeliveryInvalid)
	}
	tx, _, lastSeq, _, err := s.liveChatGroupMember(ctx, userID, deviceID, groupID, true)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if mine, err := chatGroupRole(ctx, tx, groupID, userID); err != nil {
		return err
	} else if mine != chatRoleAdmin {
		return ErrChatNotAdmin
	}
	var workspaceID string
	err = tx.QueryRow(ctx, `SELECT a.workspace_id FROM chat_group_roles r JOIN agent_accounts a ON a.id = $2 AND a.kind = 'agent'
		WHERE r.group_id = $1 AND r.user_id = $3`, groupID, agentID, chatAgentPerson+agentID).Scan(&workspaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAgentNotFound
	}
	if err != nil {
		return fmt.Errorf("economy: chat agents: %w", err)
	}
	if err := setChatGroupAgentAsk(ctx, tx, groupID, workspaceID, agentID, whoMayAsk, userID, lastSeq); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	slog.Info("chat agents: who may ask an agent set", "changes", 1)
	return nil
}

// setChatGroupAgentAsk keeps who may ask agentID in groupID inside tx, set by admin, and records the change as a
// membership event at seq. Setting what it already is changes nothing and records nothing.
func setChatGroupAgentAsk(ctx context.Context, tx pgx.Tx, groupID []byte, workspaceID, agentID, whoMayAsk, admin string, seq int64) error {
	var current string
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT who_may_ask FROM chat_group_agent_askers WHERE group_id = $1 AND agent_id = $2), $3)`,
		groupID, agentID, ChatAgentAskPending).Scan(&current); err != nil {
		return fmt.Errorf("economy: chat agents: %w", err)
	}
	if current == whoMayAsk {
		return nil
	}
	var err error
	if whoMayAsk == ChatAgentAskPending {
		_, err = tx.Exec(ctx, `DELETE FROM chat_group_agent_askers WHERE group_id = $1 AND agent_id = $2`, groupID, agentID)
	} else {
		_, err = tx.Exec(ctx, `INSERT INTO chat_group_agent_askers (group_id, agent_id, workspace_id, who_may_ask, set_by) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (group_id, agent_id) DO UPDATE SET who_may_ask = EXCLUDED.who_may_ask, set_by = EXCLUDED.set_by, set_at = now()`,
			groupID, agentID, workspaceID, whoMayAsk, admin)
	}
	if err != nil {
		return fmt.Errorf("economy: chat agents: %w", err)
	}
	return addChatGroupEvent(ctx, tx, groupID, seq, "agent_ask_"+whoMayAsk, &admin, chatAgentPerson+agentID)
}

// chatGroupAgentAsk is who may ask agentID in groupID, and the name its owner shows in chat ("" when none).
func (s *DualTokenStore) chatGroupAgentAsk(ctx context.Context, groupID []byte, agentID string) (string, string, error) {
	var who, owner string
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE((SELECT who_may_ask FROM chat_group_agent_askers WHERE group_id = $1 AND agent_id = $2), $3),
		COALESCE((SELECT p.name FROM agent_accounts a JOIN chat_profiles p ON p.user_id = a.owner_user_id WHERE a.id = $2), '')`,
		groupID, agentID, ChatAgentAskPending).Scan(&who, &owner); err != nil {
		return "", "", fmt.Errorf("economy: chat agents: %w", err)
	}
	return who, owner, nil
}

// chatAgentAskGate unmarks every line of fresh that asks the agent named name but is not its owner's, unless an admin
// of groupID let everyone here ask it, and answers the lines to post to those it refused: one per asker, unless st
// shows they were told so, under this setting, within chatAgentAskNoticeEvery. It notes each one told in st, and answers whether any line
// still asks the agent.
func (s *DualTokenStore) chatAgentAskGate(ctx context.Context, agentID, name string, groupID []byte, fresh []chatAgentLine, st *chatAgentState) ([]string, bool, error) {
	asked := false
	for _, l := range fresh {
		asked = asked || l.Asked
	}
	if !asked {
		return nil, false, nil
	}
	who, owner, err := s.chatGroupAgentAsk(ctx, groupID, agentID)
	if err != nil {
		return nil, false, err
	}
	if who == ChatAgentAskEveryone {
		return nil, true, nil
	}
	if owner == "" {
		owner = "its owner"
	}
	line := fmt.Sprintf(ChatAgentAskOwnerLine, owner, name)
	if who == ChatAgentAskPending {
		line = fmt.Sprintf(ChatAgentAskPendingLine, owner, name)
	}
	now := time.Now().UTC()
	for p, at := range st.Told {
		if now.Sub(at) >= chatAgentAskNoticeEvery {
			delete(st.Told, p)
		}
	}
	var lines []string
	asked = false
	for i := range fresh {
		l := &fresh[i]
		if !l.Asked || l.FromOwner {
			asked = asked || l.Asked
			continue
		}
		l.Asked = false
		// Per asker and per setting: an admin's change makes a refusal news again.
		key := who + "|" + l.asker
		if _, told := st.Told[key]; told {
			continue
		}
		if st.Told == nil {
			st.Told = map[string]time.Time{}
		}
		st.Told[key] = now
		lines = append(lines, line)
	}
	if len(lines) > 0 || !asked {
		slog.Info("chat agents: a question by someone its owner did not let ask it, not asked", "told", len(lines))
	}
	return lines, asked, nil
}
