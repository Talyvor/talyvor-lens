-- B68.2 — a thread per agent, kept on the server: what the owner (or a person with a role) and the agent write to
-- each other. Text only, up to 4,000 characters, key-shaped strings cut before it is kept (economy.CleanThreadBody).
-- The first line of an agent chat is drawn by the apps, never stored here.
CREATE TABLE IF NOT EXISTS agent_thread_messages (
    id           BIGSERIAL PRIMARY KEY,
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    agent_id     TEXT NOT NULL REFERENCES agent_accounts (id) ON DELETE CASCADE,
    author       TEXT NOT NULL CHECK (author IN ('owner', 'agent')),
    author_id    TEXT NOT NULL CHECK (author_id <> ''),          -- the person's user id, or the agent's id
    body         TEXT NOT NULL CHECK (body <> ''),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_agent_thread_messages_thread ON agent_thread_messages (workspace_id, agent_id, created_at, id);

-- When each person last read an agent's thread: the agent's messages after it are unread for them.
CREATE TABLE IF NOT EXISTS agent_thread_reads (
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    agent_id     TEXT NOT NULL REFERENCES agent_accounts (id) ON DELETE CASCADE,
    user_id      TEXT NOT NULL CHECK (user_id <> ''),
    read_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, agent_id, user_id)
);
