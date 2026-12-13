-- B68.35 — a link for someone not on Talyvor yet (Talyvor Chat Phase 2). A person sends a link, through the phone's
-- share sheet or in one text to one UK number; it opens sign-up, and once the one who opens it has passed the identity
-- check, using it makes the two contacts. A link works once and for 14 days.

-- Each link: only its token's SHA-256 is kept, never the token. inviter_id is the person who sent it; their handle
-- going takes their links with it. via says how it went: shared as a link, or texted (the number is never kept).
CREATE TABLE IF NOT EXISTS chat_invites (
    id           TEXT PRIMARY KEY CHECK (id LIKE 'ci\_%'),
    token_sha256 TEXT NOT NULL UNIQUE CHECK (token_sha256 ~ '^[0-9a-f]{64}$'),
    inviter_id   TEXT NOT NULL REFERENCES chat_profiles (user_id) ON DELETE CASCADE,
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    via          TEXT NOT NULL CHECK (via IN ('link', 'text')),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at   TIMESTAMPTZ NOT NULL,
    used_at      TIMESTAMPTZ,
    used_by      TEXT,
    CHECK (expires_at > created_at),
    CHECK ((used_at IS NULL) = (used_by IS NULL))
);
-- The texts a person sent in the last day, for their limit.
CREATE INDEX IF NOT EXISTS idx_chat_invites_texts ON chat_invites (inviter_id, created_at DESC) WHERE via = 'text';

-- Numbers that answered STOP: the SHA-256 of the number (as ChatPhoneDigest makes it), never the number. Never texted
-- again, whoever asks; kept for good, since it belongs to no workspace.
CREATE TABLE IF NOT EXISTS chat_text_stops (
    phone_sha256 TEXT PRIMARY KEY CHECK (phone_sha256 ~ '^[0-9a-f]{64}$'),
    stopped_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
