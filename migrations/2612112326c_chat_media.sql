-- B68.24 — the encrypted media store: photos, files and voice notes for encrypted chats, which the phone encrypts with
-- a fresh key it sends inside the chat's encrypted message, so Lens holds only ciphertext. Lens keeps no name, type or
-- size beyond the byte count: the uploading device, a hash of the fetch token, the bytes in chunks, and the groups
-- whose messages named it. Chunks are written as they arrive; the media counts and is fetchable once stored. Kept
-- 30 days, then deleted.
CREATE TABLE IF NOT EXISTS chat_media (
    id         TEXT PRIMARY KEY,
    device_id  TEXT NOT NULL REFERENCES chat_devices (id) ON DELETE CASCADE, -- the device that uploaded it
    token_hash BYTEA NOT NULL CHECK (octet_length(token_hash) = 32),          -- SHA-256 of the fetch token
    bytes      BIGINT NOT NULL CHECK (bytes BETWEEN 1 AND 104857600),
    stored     BOOLEAN NOT NULL DEFAULT false,                                -- every chunk written and the count set
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_chat_media_device ON chat_media (device_id);
CREATE INDEX IF NOT EXISTS idx_chat_media_created ON chat_media (created_at);

-- The ciphertext, a MiB a chunk, in order from 0.
CREATE TABLE IF NOT EXISTS chat_media_chunks (
    media_id TEXT NOT NULL REFERENCES chat_media (id) ON DELETE CASCADE,
    n        INTEGER NOT NULL CHECK (n >= 0),
    data     BYTEA NOT NULL CHECK (octet_length(data) BETWEEN 1 AND 1048576),
    PRIMARY KEY (media_id, n)
);

-- A message in a group that named the media (B68.22): the devices that were members for that message fetch it.
CREATE TABLE IF NOT EXISTS chat_media_groups (
    media_id TEXT NOT NULL REFERENCES chat_media (id) ON DELETE CASCADE,
    group_id BYTEA NOT NULL REFERENCES chat_groups (group_id) ON DELETE CASCADE,
    seq      BIGINT NOT NULL,
    PRIMARY KEY (media_id, group_id, seq)
);
CREATE INDEX IF NOT EXISTS idx_chat_media_groups_group ON chat_media_groups (group_id);
