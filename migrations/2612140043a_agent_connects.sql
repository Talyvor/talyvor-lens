-- B68.60 — Connect an agent by scanning its code. An agent built elsewhere shows a code holding a connect request its
-- builder signed with an Ed25519 key: who built it, what runs it, and what it asks for (its own account, its own card,
-- to pay up to an amount on its own, to read the chats it is added to). The owner scans it, sees exactly that, and on
-- their passkey or phone's signature over a challenge for that request the agent is created in their workspace with
-- exactly those rules. One row per code connected: its id is the hash of the signed request, so a code connects once.
-- The builder then takes the agent's key once, with a signature by the same key; the key itself is never kept here.
CREATE TABLE IF NOT EXISTS agent_connects (
    id            TEXT PRIMARY KEY,                                      -- acr_…, from the SHA-256 of the signed request
    workspace_id  TEXT NOT NULL CHECK (workspace_id <> ''),
    agent_id      TEXT NOT NULL CHECK (agent_id <> ''),
    builder_key   BYTEA NOT NULL CHECK (octet_length(builder_key) = 32), -- the Ed25519 public key that signed the request
    built_by      TEXT NOT NULL,
    runs_on       TEXT NOT NULL,
    asks          JSONB NOT NULL,                                        -- exactly what the owner signed for
    read_chats    BOOLEAN NOT NULL,                                      -- asked to read the chats it is added to
    connected_by  TEXT NOT NULL,                                         -- the owner who signed
    connected_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    key_given_at  TIMESTAMPTZ                                            -- the builder took the agent's key: never again
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_connects_agent ON agent_connects (agent_id);
CREATE INDEX IF NOT EXISTS idx_agent_connects_workspace ON agent_connects (workspace_id, connected_at);
