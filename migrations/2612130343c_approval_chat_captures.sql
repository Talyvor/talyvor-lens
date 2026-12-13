-- B68.77 — what a test (synthetic) workspace's Slack, Teams or Discord webhook would be sent.
--
-- A synthetic workspace's approvals and receipts are never sent over the network: each post's exact JSON body is kept
-- here instead, with its kind and whether it is an approval or a receipt, for the testers to read through
-- GET /v1/synthetic/workspaces/{wsID}/approval-chat/posts. Only the latest 100 of a workspace are kept. The webhook's
-- URL is never here.
CREATE TABLE IF NOT EXISTS approval_chat_captures (
    id           BIGSERIAL PRIMARY KEY,
    workspace_id TEXT NOT NULL,
    kind         TEXT NOT NULL,
    what         TEXT NOT NULL CHECK (what IN ('approval', 'receipt')),
    body         JSONB NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_approval_chat_captures_workspace ON approval_chat_captures (workspace_id, id);
