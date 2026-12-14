-- B68.41 — a group's pot on its Room's wallet (Talyvor Chat Phase 3, CHAT-DESIGN.md section 8, screen 6).
--
-- room_pots:  a room's one pot: the currency it is held in (the room wallet's account in that currency), the goal its
--             bar fills toward, and the split agreed up front — equal, or set shares by member workspace in basis
--             points summing to 10,000 — shown on every add. closed_at: the pot was returned and closed, and takes no
--             more adds.
-- pot_shares: one row a member's add or a return to them, written in the transaction of its money entry (entry_id).
--             An add is a payment from the member to the pot's owner (person_payments), credited to the room's wallet;
--             a return pays them back their part of what is left, and settles every add it returns (settled_by).
--             payer_person is the person who signed it, '' for a credential that names none. It explains
--             money_entries, so it outlives its room (no cascade) and is kept as a financial record.
CREATE TABLE IF NOT EXISTS room_pots (
    room_id      TEXT PRIMARY KEY REFERENCES rooms (id) ON DELETE CASCADE,
    currency     TEXT NOT NULL CHECK (currency IN ('GBP', 'EUR', 'USD', 'USDC')),
    goal_minor   BIGINT NOT NULL DEFAULT 0 CHECK (goal_minor >= 0),
    split        TEXT NOT NULL DEFAULT 'equal' CHECK (split IN ('equal', 'set')),
    shares       JSONB NOT NULL DEFAULT '{}'::jsonb,
    opened_by    TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    closed_at    TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS pot_shares (
    id                 BIGSERIAL PRIMARY KEY,
    room_id            TEXT NOT NULL CHECK (room_id <> ''),
    kind               TEXT NOT NULL CHECK (kind IN ('add', 'return')),
    payer_workspace_id TEXT NOT NULL CHECK (payer_workspace_id <> ''),
    payer_person       TEXT NOT NULL DEFAULT '',
    payer_account_id   TEXT NOT NULL CHECK (payer_account_id <> ''),
    payer_shown_name   TEXT NOT NULL CHECK (payer_shown_name <> ''),
    amount_minor       BIGINT NOT NULL CHECK (amount_minor > 0),
    currency           TEXT NOT NULL CHECK (currency IN ('GBP', 'EUR', 'USD', 'USDC')),
    funding            TEXT NOT NULL CHECK (funding IN ('test', 'live')),
    entry_id           TEXT NOT NULL CHECK (entry_id <> ''),
    return_key         TEXT,
    settled_by         TEXT,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (entry_id, payer_workspace_id),
    CHECK ((kind = 'return') = (return_key IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS pot_shares_room ON pot_shares (room_id, created_at);
CREATE INDEX IF NOT EXISTS pot_shares_payer ON pot_shares (payer_workspace_id);
-- A return pays each account a payer added from once, per funding.
CREATE UNIQUE INDEX IF NOT EXISTS pot_shares_return_once ON pot_shares (room_id, return_key, payer_account_id, funding) WHERE kind = 'return';
