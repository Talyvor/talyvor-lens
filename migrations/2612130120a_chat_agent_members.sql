-- B68.39 — an agent as a member of an encrypted group (Talyvor Chat Phase 3). An agent joins a chat only when its owner,
-- a member of the chat, adds it: Lens makes the agent one chat device of kind 'agent', whose person is 'agent:<id>', with
-- an MLS credential that says it is an AI agent and names its owner, and a key package the owner's device adds with a
-- Commit like any other. Unlike a person's, the agent's private keys are made by Lens and kept only sealed
-- (internal/envelope, under LENS_PROVIDER_SECRET_KEK), opened inside the agent service when the agent reads or answers a
-- chat it is in. The owner is read from agent_accounts each time, never copied here.
ALTER TABLE chat_devices DROP CONSTRAINT IF EXISTS chat_devices_kind_check;
ALTER TABLE chat_devices ADD CONSTRAINT chat_devices_kind_check CHECK (kind IN ('app', 'web', 'agent'));

-- Each agent's one chat device and its MLS signature private key, sealed.
CREATE TABLE IF NOT EXISTS chat_agent_devices (
    device_id            TEXT PRIMARY KEY REFERENCES chat_devices (id) ON DELETE CASCADE,
    workspace_id         TEXT NOT NULL CHECK (workspace_id <> ''),
    agent_id             TEXT NOT NULL UNIQUE REFERENCES agent_accounts (id) ON DELETE CASCADE,
    signature_key_sealed JSONB NOT NULL,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The private halves of each key package Lens made for an agent's device (its HPKE init key and its leaf's encryption
-- key), sealed, for the agent service to open the Welcome that adds it and the chat after.
CREATE TABLE IF NOT EXISTS chat_agent_key_packages (
    key_package_id BIGINT PRIMARY KEY REFERENCES chat_key_packages (id) ON DELETE CASCADE,
    device_id      TEXT NOT NULL REFERENCES chat_agent_devices (device_id) ON DELETE CASCADE,
    workspace_id   TEXT NOT NULL CHECK (workspace_id <> ''),
    private_sealed JSONB NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_chat_agent_key_packages_device ON chat_agent_key_packages (device_id);
