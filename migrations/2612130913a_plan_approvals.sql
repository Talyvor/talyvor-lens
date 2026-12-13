-- B69.9 — one signed yes for a whole plan (internal/economy/plan_approvals.go).
--
-- plan_approvals is what one plan approval names: the plan, every chosen item (its service, reference, kind, dates,
-- title and price) and the total, as Lens built it when the agent asked (plan_request_approval), and the SHA-256 digest
-- of exactly that. The approval itself is an agent_approvals row like every other, found by its agent and fingerprint
-- (which holds the digest); the owner's signed statement (agent_approvals.owner_statement) carries the same plan, items,
-- total and digest. A booking is made under it only while its item and price are what was signed.
CREATE TABLE IF NOT EXISTS plan_approvals (
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    agent_id     TEXT NOT NULL CHECK (agent_id <> ''),
    fingerprint  TEXT NOT NULL CHECK (fingerprint <> ''),
    plan_id      TEXT NOT NULL CHECK (plan_id <> ''),
    title        TEXT NOT NULL,
    items        JSONB NOT NULL,
    currency     TEXT NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    total_minor  BIGINT NOT NULL CHECK (total_minor > 0),
    digest       TEXT NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, agent_id, fingerprint)
);
CREATE INDEX IF NOT EXISTS idx_plan_approvals_plan ON plan_approvals (workspace_id, plan_id);

-- The plan approval a booking was made under; '' when it was not.
ALTER TABLE service_bookings ADD COLUMN IF NOT EXISTS plan_approval_id TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_service_bookings_plan_approval ON service_bookings (plan_approval_id) WHERE plan_approval_id <> '';
