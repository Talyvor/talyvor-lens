-- B69.6 — book one item in Sandbox through today's signed approval (internal/economy/service_bookings.go).
--
-- One row per booking an agent asked for: one chosen item of one of its plans, at the price the plan holds, under
-- Lens's key holding the workspace, the agent, the plan, the item and the amount, so a retry books and pays at most
-- once. It explains the money it moved (money_entries: the hold, then the payment or the hold given back), the
-- approval it waited for, and the service's own reference for the booking. No foreign key to the plan: a booking that
-- moved money is a financial record and outlives its plan.
CREATE TABLE IF NOT EXISTS service_bookings (
    id              TEXT PRIMARY KEY CHECK (id ~ '^sbk_[a-z0-9]{1,40}$'),
    workspace_id    TEXT NOT NULL CHECK (workspace_id <> ''),
    agent_id        TEXT NOT NULL,
    plan_id         TEXT NOT NULL,
    plan_item_id    BIGINT NOT NULL,
    provider_id     TEXT NOT NULL REFERENCES service_providers (id),
    service_name    TEXT NOT NULL CHECK (service_name <> ''),
    ref             TEXT NOT NULL CHECK (ref <> ''),
    kind            TEXT NOT NULL,
    title           TEXT NOT NULL,
    amount_minor    BIGINT NOT NULL CHECK (amount_minor >= 0),  -- 0: no money moves ("Pay there", or free to hold)
    currency        TEXT NOT NULL DEFAULT '' CHECK (currency = '' OR currency ~ '^[A-Z]{3}$'),
    funding         TEXT NOT NULL DEFAULT 'test' CHECK (funding IN ('test', 'live')),
    idempotency_key TEXT NOT NULL CHECK (idempotency_key <> ''),
    status          TEXT NOT NULL CHECK (status IN ('asked', 'awaiting_approval', 'booking', 'booked', 'failed')),
    attempt         INT NOT NULL DEFAULT 0,                    -- each hold of a booking tried again after a failure
    approval_id     TEXT NOT NULL DEFAULT '',
    hold_account_id TEXT NOT NULL DEFAULT '',
    paid_from       TEXT NOT NULL DEFAULT '',                   -- the agent's account it was held from
    booking_code    TEXT NOT NULL DEFAULT '',                   -- the service's reference; never in an agent's tool result
    paid            BOOLEAN NOT NULL DEFAULT false,             -- the payment posted from the hold
    needs_operator  BOOLEAN NOT NULL DEFAULT false,             -- booked, and its payment did not post: an operator looks
    detail          TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, idempotency_key)
);
CREATE INDEX IF NOT EXISTS idx_service_bookings_plan ON service_bookings (workspace_id, plan_id) WHERE status IN ('booking', 'booked');
CREATE INDEX IF NOT EXISTS idx_service_bookings_operator ON service_bookings (updated_at) WHERE needs_operator;
