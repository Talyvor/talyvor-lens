-- B68.23 — people on Talyvor: handles, finding someone, contacts and blocking (Talyvor Chat Phase 2). A person
-- (user_id, the one their session names) takes a handle and the name others see; others find them by the exact
-- handle, or by one phone number compared hashed, and only while their identity check stands. Contacts are asked,
-- accepted or declined; a block either way hides each from the other's search, ends their contact and stops what the
-- blocked person sends reaching the one who blocked them.

-- A person's handle and the name they chose. handle_key folds what reads alike (dots and underscores go, 0 reads as o,
-- 1 as l, rn as m, vv as w), so two handles that read alike can't both be held. The id is what the apps see of the
-- person: never their user id, which is an account's id.
CREATE TABLE IF NOT EXISTS chat_profiles (
    id                TEXT PRIMARY KEY CHECK (id LIKE 'cp\_%'),
    user_id           TEXT NOT NULL UNIQUE CHECK (user_id <> ''),
    workspace_id      TEXT NOT NULL CHECK (workspace_id <> ''),
    handle            TEXT NOT NULL UNIQUE CHECK (handle ~ '^[a-z0-9._]{3,30}$'),
    handle_key        TEXT NOT NULL UNIQUE CHECK (handle_key <> ''),
    name              TEXT NOT NULL CHECK (char_length(name) BETWEEN 1 AND 40),
    handle_changed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- One row a pair of people: who asked whom, and where it stands. workspace_id is the asker's. Both hold a handle, so
-- either one's profile going takes the row with it.
CREATE TABLE IF NOT EXISTS chat_contacts (
    asker_id     TEXT NOT NULL REFERENCES chat_profiles (user_id) ON DELETE CASCADE,
    asked_id     TEXT NOT NULL REFERENCES chat_profiles (user_id) ON DELETE CASCADE,
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    status       TEXT NOT NULL CHECK (status IN ('asked', 'accepted', 'declined')),
    asked_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    answered_at  TIMESTAMPTZ,
    PRIMARY KEY (asker_id, asked_id),
    CHECK (asker_id <> asked_id)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_chat_contacts_pair ON chat_contacts (LEAST(asker_id, asked_id), GREATEST(asker_id, asked_id));
CREATE INDEX IF NOT EXISTS idx_chat_contacts_asked ON chat_contacts (asked_id);

-- Who blocked whom: the blocker's, kept under their workspace and gone with it. Not tied to the blocked person's
-- profile, so a block outlasts their leaving and holds if the same person comes back under the same account.
CREATE TABLE IF NOT EXISTS chat_blocks (
    blocker_id   TEXT NOT NULL CHECK (blocker_id <> ''),
    blocked_id   TEXT NOT NULL CHECK (blocked_id <> ''),
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    blocked_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (blocker_id, blocked_id),
    CHECK (blocker_id <> blocked_id)
);
CREATE INDEX IF NOT EXISTS idx_chat_blocks_blocked ON chat_blocks (blocked_id);

-- When each person looked someone up, for the limit an hour; kept an hour. Never what they looked for.
CREATE TABLE IF NOT EXISTS chat_people_finds (
    id           BIGSERIAL PRIMARY KEY,
    user_id      TEXT NOT NULL CHECK (user_id <> ''),
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    found_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_chat_people_finds_user ON chat_people_finds (user_id, found_at DESC);

-- A phone number is looked up by its SHA-256, so a find compares hashes. E.164 holds only + and digits, so the cast to
-- bytea is the number's bytes.
CREATE INDEX IF NOT EXISTS idx_people_phone_sha256 ON people (sha256(phone::bytea));
