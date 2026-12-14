-- B69.10 — a plan in a group, shown to its members, locked by the owner (internal/economy/plan_groups.go).
--
-- plan_group_shares: the encrypted groups a plan is shared into, by its agent's owner or by the agent itself, both
-- members of the group. The plan stays the owner's: the group's members read it through Lens, never a booking's
-- code, a traveller or a payment. shared_by is the owner's user id, or "agent:<id>".
CREATE TABLE IF NOT EXISTS plan_group_shares (
    plan_id      TEXT NOT NULL REFERENCES plans (id) ON DELETE CASCADE,
    group_id     BYTEA NOT NULL REFERENCES chat_groups (group_id) ON DELETE CASCADE,
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    shared_by    TEXT NOT NULL CHECK (shared_by <> ''),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (plan_id, group_id)
);
CREATE INDEX IF NOT EXISTS idx_plan_group_shares_group ON plan_group_shares (group_id, created_at);
CREATE INDEX IF NOT EXISTS idx_plan_group_shares_workspace ON plan_group_shares (workspace_id);

-- The owner's lock: while locked_until is ahead, the plan's items and prices don't change. It is the earliest time a
-- chosen item's price holds until; a chosen item's price the service quotes differently ends it at once.
ALTER TABLE plans ADD COLUMN IF NOT EXISTS locked_at TIMESTAMPTZ;
ALTER TABLE plans ADD COLUMN IF NOT EXISTS locked_until TIMESTAMPTZ;

-- Sharing, locking and unlocking are lines in each group the plan is in: subject "agent:<id>" (the plan's agent), the
-- plan they are about, and what the line says (its title, and for a changed price the item, what it was and is now).
ALTER TABLE chat_group_events ADD COLUMN IF NOT EXISTS plan_id TEXT REFERENCES plans (id) ON DELETE CASCADE;
ALTER TABLE chat_group_events ADD COLUMN IF NOT EXISTS detail JSONB;
CREATE INDEX IF NOT EXISTS idx_chat_group_events_plan ON chat_group_events (plan_id) WHERE plan_id IS NOT NULL;
ALTER TABLE chat_group_events DROP CONSTRAINT IF EXISTS chat_group_events_kind_check;
ALTER TABLE chat_group_events ADD CONSTRAINT chat_group_events_kind_check CHECK (kind IN ('added', 'removed', 'left',
    'made_admin', 'made_member', 'agent_ask_everyone', 'agent_ask_owner', 'agent_ask_pending',
    'plan_shared', 'plan_unshared', 'plan_locked', 'plan_unlocked'));
