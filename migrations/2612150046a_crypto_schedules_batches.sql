-- B48.13 — scheduled, recurring and batch crypto sends (internal/economy/agent_crypto_schedules.go).
--
-- A standing order may now pay USDC out of the agent's smart account: to_crypto is the destination as the owner typed
-- it (an address, an ENS name, a saved name or a person), crypto_address the address it resolved to when the owner
-- signed the order, network the network. Each tick is one B48.9 send by the agent's key under the tick's key
-- "schedule:<id>:<tick>", inside the owner's signed spend permission; a tick outside it waits for the owner. The send
-- names its schedule (schedule_id) or its batch (batch_id).
--
-- agent_crypto_batches: one row per batch, keyed by the owner's idempotency key and signed once for all its lines.
-- agent_crypto_batch_lines: each line as asked; reason is set for a line that never became a send (an address that
--                           does not resolve, an amount that is not positive), so it fails alone. A line that did is the
--                           send under the key "batch:<batch id>:<line>".
ALTER TABLE agent_payment_schedules ADD COLUMN IF NOT EXISTS to_crypto TEXT;
ALTER TABLE agent_payment_schedules ADD COLUMN IF NOT EXISTS crypto_address TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_payment_schedules ADD COLUMN IF NOT EXISTS network TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_payment_schedules DROP CONSTRAINT IF EXISTS agent_payment_schedules_one_payee;
ALTER TABLE agent_payment_schedules ADD CONSTRAINT agent_payment_schedules_one_payee
    CHECK ((to_agent_id IS NOT NULL)::int + (to_listing_id IS NOT NULL)::int + (to_payee_id IS NOT NULL)::int
        + (to_crypto IS NOT NULL)::int = 1);
ALTER TABLE agent_payment_schedules DROP CONSTRAINT IF EXISTS agent_payment_schedules_amount_ulxc_check;
ALTER TABLE agent_payment_schedules ADD CONSTRAINT agent_payment_schedules_amount_ulxc_check
    CHECK (amount_ulxc > 0 OR ((to_payee_id IS NOT NULL OR to_crypto IS NOT NULL) AND amount_minor > 0));
ALTER TABLE agent_payment_schedules DROP CONSTRAINT IF EXISTS agent_payment_schedules_crypto;
ALTER TABLE agent_payment_schedules ADD CONSTRAINT agent_payment_schedules_crypto
    CHECK (to_crypto IS NULL OR (crypto_address <> '' AND network <> '' AND from_agent_id IS NOT NULL));

ALTER TABLE agent_crypto_sends ADD COLUMN IF NOT EXISTS schedule_id TEXT;
ALTER TABLE agent_crypto_sends ADD COLUMN IF NOT EXISTS batch_id TEXT;
CREATE INDEX IF NOT EXISTS agent_crypto_sends_unsettled ON agent_crypto_sends (updated_at)
    WHERE (schedule_id IS NOT NULL OR batch_id IS NOT NULL) AND status IN ('sending', 'sent');

CREATE TABLE IF NOT EXISTS agent_crypto_batches (
    id              TEXT PRIMARY KEY,
    workspace_id    TEXT NOT NULL CHECK (workspace_id <> ''),
    agent_id        TEXT NOT NULL CHECK (agent_id <> ''),
    idempotency_key TEXT NOT NULL CHECK (idempotency_key <> ''),
    network         TEXT NOT NULL CHECK (network <> ''),
    lines_hash      TEXT NOT NULL,
    requested_by    TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, agent_id, idempotency_key)
);

CREATE TABLE IF NOT EXISTS agent_crypto_batch_lines (
    batch_id     TEXT NOT NULL REFERENCES agent_crypto_batches (id) ON DELETE CASCADE,
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    line         INT NOT NULL CHECK (line >= 0),
    to_input     TEXT NOT NULL,
    to_address   TEXT NOT NULL DEFAULT '',
    amount_minor BIGINT NOT NULL,
    reason       TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (batch_id, line)
);
