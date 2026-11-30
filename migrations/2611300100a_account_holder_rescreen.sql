-- B30.154 — account holders are screened again whenever the sanctions lists change, and none is left unscreened.
--
-- Every name an account holder was screened by (B30.149: the name the account opened with, each name an identity or
-- company check verified, each director and person with significant control) is kept here once it has been screened,
-- with its country: the names screened again after each list refresh, and the record that an account was screened at
-- all. Only the name and country: never a date of birth.
CREATE TABLE IF NOT EXISTS account_holder_screenings (
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    name         TEXT NOT NULL CHECK (name <> ''),
    country      TEXT NOT NULL DEFAULT '',
    screened_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, name)
);

-- The list versions (screening_lists.version, list:version joined by commas) every account holder was last screened
-- against: a refresh that moves one screens them all again. One row.
CREATE TABLE IF NOT EXISTS account_rescreen_lists (
    id            BOOLEAN PRIMARY KEY DEFAULT true CHECK (id),
    lists         TEXT NOT NULL,
    rescreened_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
