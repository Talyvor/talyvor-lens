-- B69.11 — the plan's pot: shares held in each payer's own account until the owner's yes books the plan
-- (internal/economy/plan_pots.go).
--
-- plan_pots: a locked plan's pot in the group it is shared into: its currency and total (the chosen items not yet
-- booked), how it is split, when the shares are due, and until when the plan's prices hold. One open or moved pot per
-- plan; once released or settled a plan may have another. account_id is the plan's own account under its agent,
-- opened when the owner's signed yes moves the shares, and the plan's bookings pay from it.
CREATE TABLE IF NOT EXISTS plan_pots (
    id                 TEXT PRIMARY KEY CHECK (id LIKE 'ppot\_%'),
    plan_id            TEXT NOT NULL CHECK (plan_id <> ''),
    workspace_id       TEXT NOT NULL CHECK (workspace_id <> ''),
    agent_id           TEXT NOT NULL CHECK (agent_id <> ''),
    group_id           BYTEA NOT NULL,
    currency           TEXT NOT NULL,
    total_minor        BIGINT NOT NULL CHECK (total_minor > 0),
    split              TEXT NOT NULL CHECK (split IN ('equal', 'by_item', 'custom')),
    due_at             TIMESTAMPTZ NOT NULL,
    holds_until        TIMESTAMPTZ NOT NULL,
    status             TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'moved', 'released', 'settled')),
    closed_why         TEXT NOT NULL DEFAULT '' CHECK (closed_why IN ('', 'cancelled', 'lapsed', 'booked')),
    account_id         TEXT,
    remainder_minor    BIGINT NOT NULL DEFAULT 0 CHECK (remainder_minor >= 0),
    remainder_entry_id TEXT,
    opened_by          TEXT NOT NULL CHECK (opened_by <> ''),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    closed_at          TIMESTAMPTZ
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_plan_pots_live ON plan_pots (plan_id) WHERE status IN ('open', 'moved');
CREATE INDEX IF NOT EXISTS idx_plan_pots_workspace ON plan_pots (workspace_id);
CREATE INDEX IF NOT EXISTS idx_plan_pots_lapse ON plan_pots (holds_until) WHERE status IN ('open', 'moved');

-- plan_pot_shares: each person's share of a pot, in the group's member order, and what became of it: held in the
-- payer's own account (hold_entry_id), paid to the plan's account at the owner's yes (moved_entry_id), and given back,
-- the whole hold released or a part of what was not used returned (back_entry_id, back_minor).
CREATE TABLE IF NOT EXISTS plan_pot_shares (
    pot_id             TEXT NOT NULL REFERENCES plan_pots (id),
    user_id            TEXT NOT NULL CHECK (user_id <> ''),
    position           INT NOT NULL,
    workspace_id       TEXT NOT NULL CHECK (workspace_id <> ''),
    amount_minor       BIGINT NOT NULL CHECK (amount_minor > 0),
    currency           TEXT NOT NULL,
    payer_workspace_id TEXT,
    payer_account_id   TEXT,
    hold_account_id    TEXT,
    hold_entry_id      TEXT,
    paid_at            TIMESTAMPTZ,
    moved_entry_id     TEXT,
    back_entry_id      TEXT,
    back_minor         BIGINT NOT NULL DEFAULT 0 CHECK (back_minor >= 0),
    PRIMARY KEY (pot_id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_plan_pot_shares_workspace ON plan_pot_shares (workspace_id);
CREATE INDEX IF NOT EXISTS idx_plan_pot_shares_payer ON plan_pot_shares (payer_workspace_id) WHERE payer_workspace_id IS NOT NULL;

-- A booking of a plan whose pot moved is held from the plan's account, and a failed one goes back there.
ALTER TABLE service_bookings ADD COLUMN IF NOT EXISTS paid_from_pot TEXT NOT NULL DEFAULT '';
