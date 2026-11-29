-- B48.55 — the crypto addresses on the sanctions lists (internal/screening).
--
-- OFAC's SDN list names the crypto addresses each designation holds ("Digital Currency Address - XBT …" in its
-- remarks). screening_addresses keeps each with its asset and the SDN entry it belongs to, replaced in the same
-- transaction as the list's names on every download, so a screening never sees half a list and the addresses are as
-- old as the list. match_key is the address as it is compared: an EVM address in lower case, any other exactly.
-- Mixers' addresses are not here: they are kept in the repo (internal/screening/mixers.csv).

ALTER TABLE screening_lists ADD COLUMN IF NOT EXISTS addresses INTEGER NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS screening_addresses (
    list      TEXT NOT NULL REFERENCES screening_lists (list),
    entry_id  TEXT NOT NULL,                     -- the list's own id for whom the address belongs to
    asset     TEXT NOT NULL CHECK (asset <> ''), -- as the list names it: XBT, ETH, USDT…
    address   TEXT NOT NULL CHECK (address <> ''),
    match_key TEXT NOT NULL CHECK (match_key <> ''),
    name      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_screening_addresses_list ON screening_addresses (list);
