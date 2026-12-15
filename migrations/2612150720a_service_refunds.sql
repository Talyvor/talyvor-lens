-- B69.12 — a later refund goes back to the people who paid, in the same shares (internal/economy/service_refunds.go).
--
-- service_refunds: each refund a service made for a booking, once per the service's own id for it: the amount, the
-- money entry that brought it back from the service, and when the booking was paid from a plan's pot, that pot and
-- what rounding left to the owner.
CREATE TABLE IF NOT EXISTS service_refunds (
    id                 TEXT PRIMARY KEY CHECK (id LIKE 'srf\_%'),
    workspace_id       TEXT NOT NULL CHECK (workspace_id <> ''),
    booking_id         TEXT NOT NULL REFERENCES service_bookings (id),
    refund_ref         TEXT NOT NULL CHECK (refund_ref <> ''),
    amount_minor       BIGINT NOT NULL CHECK (amount_minor > 0),
    currency           TEXT NOT NULL,
    entry_id           TEXT NOT NULL,
    pot_id             TEXT REFERENCES plan_pots (id),
    to_account_id      TEXT NOT NULL,
    remainder_minor    BIGINT NOT NULL DEFAULT 0 CHECK (remainder_minor >= 0),
    remainder_entry_id TEXT,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (booking_id, refund_ref)
);
CREATE INDEX IF NOT EXISTS idx_service_refunds_workspace ON service_refunds (workspace_id);

-- service_refund_returns: each payer's part of a refund of a booking paid from a pot, and its money entry.
CREATE TABLE IF NOT EXISTS service_refund_returns (
    refund_id          TEXT NOT NULL REFERENCES service_refunds (id),
    user_id            TEXT NOT NULL CHECK (user_id <> ''),
    workspace_id       TEXT NOT NULL CHECK (workspace_id <> ''),
    payer_workspace_id TEXT NOT NULL CHECK (payer_workspace_id <> ''),
    amount_minor       BIGINT NOT NULL CHECK (amount_minor > 0),
    currency           TEXT NOT NULL,
    entry_id           TEXT NOT NULL,
    PRIMARY KEY (refund_id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_service_refund_returns_workspace ON service_refund_returns (workspace_id);
CREATE INDEX IF NOT EXISTS idx_service_refund_returns_payer ON service_refund_returns (payer_workspace_id);

-- Split by item, what each person paid of each item (item id → minor units), so a refund of an item goes back to the
-- people who paid for it. Empty for an equal or a custom split: each paid for every item in proportion to their share.
ALTER TABLE plan_pot_shares ADD COLUMN IF NOT EXISTS item_parts JSONB NOT NULL DEFAULT '{}';

-- Each return is a receipt line in the pot's group: subject the person it went back to.
ALTER TABLE chat_group_events DROP CONSTRAINT IF EXISTS chat_group_events_kind_check;
ALTER TABLE chat_group_events ADD CONSTRAINT chat_group_events_kind_check CHECK (kind IN ('added', 'removed', 'left',
    'made_admin', 'made_member', 'agent_ask_everyone', 'agent_ask_owner', 'agent_ask_pending',
    'plan_shared', 'plan_unshared', 'plan_locked', 'plan_unlocked', 'plan_refund'));
