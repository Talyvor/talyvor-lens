-- B69.4 — share a plan by link (internal/economy/plan_shares.go). A plan has at most one live link: its token (32
-- URL-safe characters from crypto/rand) is the whole credential of GET /v1/public/plan-shares/{token}. The owner
-- chooses what the page shows: the prices, and who is going (the name of the person who shared it, from their
-- chat profile, only while they keep it on). Switching the link off deletes the row, so the token answers 404 and a new
-- link is a new token. Changing what it shows keeps the token.
CREATE TABLE IF NOT EXISTS plan_shares (
    id           TEXT PRIMARY KEY CHECK (id ~ '^pls_[a-z0-9]{1,40}$'),
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    plan_id      TEXT NOT NULL UNIQUE REFERENCES plans (id) ON DELETE CASCADE,
    token        TEXT NOT NULL UNIQUE CHECK (token ~ '^[A-Za-z0-9_-]{32}$'),
    show_prices  BOOLEAN NOT NULL DEFAULT false,
    show_who     BOOLEAN NOT NULL DEFAULT false,
    shared_by    TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_plan_shares_workspace ON plan_shares (workspace_id);
