-- B68.42 — gift drops in a group, equal shares claimed once each (Talyvor Chat Phase 3, economy/gift_drops.go).
--
-- gift_drops:  one row a gift a person dropped in a group chat, signed once over its challenge: the total, split into
--              `shares` equal shares of share_minor each (rounded down), paid from sender_account_id, open until
--              expires_at (at most 24 hours). Nothing moves when it is dropped. It explains the claims' money entries,
--              so it outlives its chat (no cascade) and is kept as a financial record.
-- gift_claims: one row a share claimed, written in the transaction of its payment from the sender to the claimer
--              (person_payments, entry_id). One share a person, by their chat id and by who they are; each share
--              once; never more shares than the drop has: the claims of a drop never add up to more than its total.
CREATE TABLE IF NOT EXISTS gift_drops (
    id                  TEXT PRIMARY KEY CHECK (id <> ''),
    group_id            BYTEA NOT NULL CHECK (length(group_id) > 0),
    sender_workspace_id TEXT NOT NULL CHECK (sender_workspace_id <> ''),
    sender_user_id      TEXT NOT NULL CHECK (sender_user_id <> ''),
    sender_account_id   TEXT NOT NULL CHECK (sender_account_id <> ''),
    total_minor         BIGINT NOT NULL CHECK (total_minor > 0),
    currency            TEXT NOT NULL CHECK (currency IN ('GBP', 'EUR', 'USD', 'USDC')),
    shares              INT NOT NULL CHECK (shares BETWEEN 1 AND 250),
    share_minor         BIGINT NOT NULL CHECK (share_minor > 0),
    funding             TEXT NOT NULL CHECK (funding IN ('test', 'live')),
    note                TEXT NOT NULL DEFAULT '',
    idempotency_key     TEXT NOT NULL CHECK (idempotency_key <> ''),
    expires_at          TIMESTAMPTZ NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (share_minor = total_minor / shares),
    CHECK (expires_at > created_at AND expires_at <= created_at + interval '24 hours'),
    UNIQUE (sender_workspace_id, idempotency_key)
);
CREATE INDEX IF NOT EXISTS gift_drops_group ON gift_drops (group_id, created_at);

CREATE TABLE IF NOT EXISTS gift_claims (
    drop_id              TEXT NOT NULL REFERENCES gift_drops (id),
    share                INT NOT NULL CHECK (share > 0),
    claimer_workspace_id TEXT NOT NULL CHECK (claimer_workspace_id <> ''),
    claimer_user_id      TEXT NOT NULL CHECK (claimer_user_id <> ''),
    claimer_person_id    TEXT NOT NULL CHECK (claimer_person_id <> ''),
    amount_minor         BIGINT NOT NULL CHECK (amount_minor > 0),
    entry_id             TEXT NOT NULL CHECK (entry_id <> ''),
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (drop_id, share),
    UNIQUE (drop_id, claimer_user_id),
    UNIQUE (drop_id, claimer_person_id),
    UNIQUE (entry_id)
);
CREATE INDEX IF NOT EXISTS gift_claims_claimer ON gift_claims (claimer_workspace_id);

-- A claim is one of the drop's shares, of exactly its share's amount, and never by its sender.
CREATE OR REPLACE FUNCTION gift_claims_within_drop() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    d gift_drops%ROWTYPE;
BEGIN
    SELECT * INTO d FROM gift_drops WHERE id = NEW.drop_id;
    IF NEW.share > d.shares OR NEW.amount_minor <> d.share_minor OR NEW.claimer_user_id = d.sender_user_id THEN
        RAISE EXCEPTION 'gift_claims: a claim is one of the drop''s % shares of %, never the sender''s', d.shares, d.share_minor
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS gift_claims_within_drop ON gift_claims;
CREATE TRIGGER gift_claims_within_drop BEFORE INSERT OR UPDATE ON gift_claims FOR EACH ROW EXECUTE FUNCTION gift_claims_within_drop();
