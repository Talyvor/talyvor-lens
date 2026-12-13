-- B50.73 — a call naming a chat device proves it holds that device's key. A device signs a challenge Lens issued with
-- its MLS signature key and gets a session token, valid 15 minutes, that it sends on every call naming it. Lens keeps
-- only the token's SHA-256; a device's sessions go with it.
CREATE TABLE IF NOT EXISTS chat_device_sessions (
    token_hash BYTEA PRIMARY KEY,                                         -- SHA-256 of the token, never the token
    device_id  TEXT NOT NULL REFERENCES chat_devices (id) ON DELETE CASCADE,
    opened_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_chat_device_sessions_device ON chat_device_sessions (device_id, expires_at);
