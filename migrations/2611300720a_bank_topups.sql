-- B30.26 — credits topped up by a payment from the customer's own bank (economy/money_bank_topups.go). The owner asks
-- for one and is sent to the payment-initiation partner to authorise it; nothing is credited until the partner's signed
-- webhook says the payment settled, and then once: one money entry (kind bank_topup) and one lxc_ledger purchase row,
-- in the transaction that marks the row completed. A failed or cancelled payment lands nothing; a settled notice without
-- the top-up's amount and currency lands nothing either, and flags it for an operator.
CREATE TABLE IF NOT EXISTS money_bank_topups (
    id              TEXT PRIMARY KEY,
    workspace_id    TEXT NOT NULL CHECK (workspace_id <> ''),
    idempotency_key TEXT NOT NULL CHECK (idempotency_key <> ''),
    account_id      TEXT NOT NULL REFERENCES money_accounts (id), -- the company account whose details at the partner it is paid to
    amount_minor    BIGINT NOT NULL CHECK (amount_minor > 0),
    currency        TEXT NOT NULL CHECK (currency IN ('GBP', 'EUR', 'USD')),
    funding         TEXT NOT NULL CHECK (funding IN ('test', 'live')),
    credits_ulxc    BIGINT NOT NULL CHECK (credits_ulxc > 0),     -- priced when it was asked for, rounded down
    partner         TEXT NOT NULL CHECK (partner <> ''),
    partner_ref     TEXT NOT NULL CHECK (partner_ref <> ''),
    authorise_url   TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'completed', 'failed')),
    detail          TEXT NOT NULL DEFAULT '',
    money_entry_id  TEXT REFERENCES money_entries (id),            -- set once, when it settled
    created_by      TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    settled_at      TIMESTAMPTZ,
    flagged_at      TIMESTAMPTZ,                                   -- a settled notice did not confirm the amount: an operator case
    UNIQUE (workspace_id, idempotency_key),
    UNIQUE (partner, partner_ref),
    CHECK ((status = 'completed') = (money_entry_id IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS idx_money_bank_topups_workspace ON money_bank_topups (workspace_id, created_at DESC);
