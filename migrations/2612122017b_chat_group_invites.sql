-- B68.38 — invite links for encrypted groups (Talyvor Chat Phase 3). An admin makes a link: Lens keeps only the
-- SHA-256 of its 32-character token, its expiry (at most 30 days), how many people may use it (one by default, at most
-- the chat's free places) and how many have. An admin switches it off at once. Opening it shows only the chat's member
-- count and the inviter's name. A person who uses it asks to join; an admin's device adds their devices with a Commit,
-- as Lens never adds anyone itself.
CREATE TABLE IF NOT EXISTS chat_group_invites (
    id              BIGSERIAL PRIMARY KEY,
    group_id        BYTEA NOT NULL REFERENCES chat_groups (group_id) ON DELETE CASCADE,
    token_sha256    BYTEA NOT NULL UNIQUE CHECK (octet_length(token_sha256) = 32),
    created_by      TEXT NOT NULL CHECK (created_by <> ''),
    uses            INT NOT NULL CHECK (uses BETWEEN 1 AND 250),
    used            INT NOT NULL DEFAULT 0 CHECK (used BETWEEN 0 AND uses),
    expires_at      TIMESTAMPTZ NOT NULL,
    switched_off_at TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (expires_at <= created_at + interval '30 days')
);
CREATE INDEX IF NOT EXISTS idx_chat_group_invites_group ON chat_group_invites (group_id);

-- Who asked to join a chat by a link, waiting for an admin's device to add them (added) or an admin to say no
-- (declined). user_id is the person's account, never shown: admins see their chat profile.
CREATE TABLE IF NOT EXISTS chat_group_join_requests (
    id          BIGSERIAL PRIMARY KEY,
    group_id    BYTEA NOT NULL REFERENCES chat_groups (group_id) ON DELETE CASCADE,
    invite_id   BIGINT NOT NULL REFERENCES chat_group_invites (id) ON DELETE CASCADE,
    user_id     TEXT NOT NULL CHECK (user_id <> ''),
    status      TEXT NOT NULL DEFAULT 'waiting' CHECK (status IN ('waiting', 'added', 'declined')),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    answered_at TIMESTAMPTZ
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_chat_group_join_requests_waiting ON chat_group_join_requests (group_id, user_id) WHERE status = 'waiting';
CREATE INDEX IF NOT EXISTS idx_chat_group_join_requests_user ON chat_group_join_requests (user_id);
