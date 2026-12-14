-- B68.102: a group's admin approves an agent once and picks who may ask it (economy/chat_agent_askers.go).
--
-- chat_group_agent_askers: who may ask each agent in each group, set by an admin of the group.
--   who_may_ask: everyone, or owner (only its owner). No row is pending: until an admin approves it, only its owner's
--                questions are asked. So every agent added before this reads pending, and so does one added again.
--   workspace_id: the agent's workspace, for its deletion.
--   set_by:       the admin who set it (their user id).
CREATE TABLE IF NOT EXISTS chat_group_agent_askers (
    group_id     BYTEA NOT NULL REFERENCES chat_groups (group_id) ON DELETE CASCADE,
    agent_id     TEXT NOT NULL,
    workspace_id TEXT NOT NULL,
    who_may_ask  TEXT NOT NULL CHECK (who_may_ask IN ('everyone', 'owner')),
    set_by       TEXT NOT NULL CHECK (set_by <> ''),
    set_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (group_id, agent_id)
);
CREATE INDEX IF NOT EXISTS idx_chat_group_agent_askers_workspace ON chat_group_agent_askers (workspace_id);

-- Each change is a membership event the apps draw as a centred line: actor the admin, subject "agent:<id>".
ALTER TABLE chat_group_events DROP CONSTRAINT IF EXISTS chat_group_events_kind_check;
ALTER TABLE chat_group_events ADD CONSTRAINT chat_group_events_kind_check CHECK (kind IN ('added', 'removed', 'left',
    'made_admin', 'made_member', 'agent_ask_everyone', 'agent_ask_owner', 'agent_ask_pending'));
