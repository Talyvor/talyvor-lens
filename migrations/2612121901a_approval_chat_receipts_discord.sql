-- B68.65 — Talyvor in other chats: Discord as a third kind of webhook, and receipts as well as approvals.
--
-- The workspace's one webhook now says what it is sent: approvals (as before, and the default), receipts, or both. A
-- receipt names the agent, the payee, the amount and a button that opens the agent in Talyvor; never a balance, an
-- account number or a card. Still one way: nothing comes back from Slack, Teams or Discord.
ALTER TABLE workspace_approval_chat DROP CONSTRAINT IF EXISTS workspace_approval_chat_kind_check;
ALTER TABLE workspace_approval_chat ADD CONSTRAINT workspace_approval_chat_kind_check CHECK (kind IN ('slack', 'teams', 'discord'));
ALTER TABLE workspace_approval_chat ADD COLUMN IF NOT EXISTS approvals BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE workspace_approval_chat ADD COLUMN IF NOT EXISTS receipts BOOLEAN NOT NULL DEFAULT FALSE;

-- Each payment whose receipt was posted, so a sweep that reads it again never posts it twice.
CREATE TABLE IF NOT EXISTS approval_chat_receipts (
    workspace_id TEXT NOT NULL,
    entry_id     TEXT NOT NULL,
    posted_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (workspace_id, entry_id)
);
