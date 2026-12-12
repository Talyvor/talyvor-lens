-- B69.5 — a photo, a PDF or a link in an owner's message to an agent (internal/economy/agent_thread_attachments.go).
-- A message carries at most four. A photo or a PDF is uploaded first (message_id NULL, by the person who uploaded it)
-- and named by the message that sends it; an upload no message named within an hour is deleted by the next upload in
-- that thread. A photo is kept without its metadata (internal/mediaclean), its type read from its bytes. A link is kept
-- as text and never fetched. Deleting a message deletes its attachments.
CREATE TABLE IF NOT EXISTS agent_thread_attachments (
    id           BIGSERIAL PRIMARY KEY,
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    agent_id     TEXT NOT NULL REFERENCES agent_accounts (id) ON DELETE CASCADE,
    message_id   BIGINT REFERENCES agent_thread_messages (id) ON DELETE CASCADE,
    position     SMALLINT CHECK (position BETWEEN 1 AND 4),
    uploaded_by  TEXT NOT NULL CHECK (uploaded_by <> ''),
    kind         TEXT NOT NULL CHECK (kind IN ('photo', 'pdf', 'link')),
    content_type TEXT NOT NULL CHECK (content_type <> ''),
    bytes        INT NOT NULL CHECK (bytes >= 0 AND bytes <= 10485760),
    data         BYTEA,
    url          TEXT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((kind = 'link') = (url IS NOT NULL) AND (kind = 'link') = (data IS NULL)),
    CHECK ((message_id IS NULL) = (position IS NULL)),
    UNIQUE (message_id, position)
);
CREATE INDEX IF NOT EXISTS idx_agent_thread_attachments_thread ON agent_thread_attachments (workspace_id, agent_id, message_id);

-- A message that carries attachments may have no text.
ALTER TABLE agent_thread_messages DROP CONSTRAINT IF EXISTS agent_thread_messages_body_check;
