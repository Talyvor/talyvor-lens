-- B69.44 — the agent's three questions in its thread (internal/economy/agent_thread_questions.go). An agent asks its
-- owner up to three questions at once (ask_owner), each a short label and two to five short answers; the owner (or a
-- person with a writer role) answers each one once, by choosing one of its answers, and the answer is also kept as the
-- owner's message to the agent. The choice stays as the record. No money moves.
CREATE TABLE IF NOT EXISTS agent_thread_asks (
    id           BIGSERIAL PRIMARY KEY,
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    agent_id     TEXT NOT NULL REFERENCES agent_accounts (id) ON DELETE CASCADE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_agent_thread_asks_thread ON agent_thread_asks (workspace_id, agent_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS agent_thread_questions (
    id           BIGSERIAL PRIMARY KEY,
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    ask_id       BIGINT NOT NULL REFERENCES agent_thread_asks (id) ON DELETE CASCADE,
    position     SMALLINT NOT NULL CHECK (position BETWEEN 1 AND 3),
    label        TEXT NOT NULL CHECK (label <> '' AND char_length(label) <= 40),
    answers      TEXT[] NOT NULL,
    chosen       SMALLINT,
    answered_by  TEXT,
    answered_at  TIMESTAMPTZ,
    message_id   BIGINT REFERENCES agent_thread_messages (id) ON DELETE SET NULL,
    CHECK (cardinality(answers) BETWEEN 2 AND 5),
    CHECK (chosen IS NULL OR chosen >= 0 AND chosen < cardinality(answers)),
    CHECK ((chosen IS NULL) = (answered_at IS NULL) AND (chosen IS NULL) = (answered_by IS NULL)),
    UNIQUE (ask_id, position)
);
CREATE INDEX IF NOT EXISTS idx_agent_thread_questions_ask ON agent_thread_questions (workspace_id, ask_id);
