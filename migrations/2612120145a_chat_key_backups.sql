-- B68.25 — the encrypted key backup store: one sealed backup per person of their chat keys and history, encrypted on
-- the phone with a key only the person holds (from their passkey, else a recovery code they wrote down), so Lens holds
-- an opaque blob it cannot open. Each write moves the version on and names the version it was made over, so a device
-- that did not see another device's write is refused rather than overwriting it. Deleting clears the sealed bytes and
-- keeps the row's version moving on, so an old backup cannot be written back over a version from before. Kept under the
-- workspace the person was signed in to when they last wrote it.
CREATE TABLE IF NOT EXISTS chat_key_backups (
    user_id      TEXT PRIMARY KEY CHECK (user_id <> ''),
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    version      BIGINT NOT NULL CHECK (version >= 1),
    sealed       BYTEA CHECK (octet_length(sealed) BETWEEN 1 AND 25165824), -- NULL once deleted; the version stays
    device_id    TEXT REFERENCES chat_devices (id) ON DELETE SET NULL, -- the device that wrote it
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_chat_key_backups_workspace ON chat_key_backups (workspace_id);
