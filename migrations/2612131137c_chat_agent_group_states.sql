-- B68.76 — the agent service reads and answers the encrypted chats its agent is in (Talyvor Chat Phase 3). What the
-- agent keeps of each chat between passes: its MLS group (its secrets and private keys with it) and the chat's latest
-- lines, sealed under LENS_PROVIDER_SECRET_KEK and bound to the workspace, the device and the chat, as the agent's keys
-- are (B68.39); the cursor it read up to; and a version so two passes never both send. Deleted once it is removed.
CREATE TABLE IF NOT EXISTS chat_agent_group_states (
    device_id    TEXT NOT NULL REFERENCES chat_agent_devices (device_id) ON DELETE CASCADE,
    group_id     BYTEA NOT NULL,
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    state_sealed JSONB NOT NULL,
    cursor_seq   BIGINT NOT NULL DEFAULT 0 CHECK (cursor_seq >= 0),
    version      BIGINT NOT NULL DEFAULT 1,
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (device_id, group_id)
);
CREATE INDEX IF NOT EXISTS idx_chat_agent_group_states_group ON chat_agent_group_states (group_id);
