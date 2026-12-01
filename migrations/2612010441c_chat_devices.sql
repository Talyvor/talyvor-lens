-- B68.21 — devices and the key directory for encrypted chats (MLS, RFC 9420). Lens keeps each person's chat devices
-- with only their public halves, and the MLS key packages they upload for others to add them to a chat; it never holds
-- a private key and never reads a message. A device is a person's (user_id), kept under the workspace they were signed
-- in to when they added it.
CREATE TABLE IF NOT EXISTS chat_devices (
    id                 TEXT PRIMARY KEY,
    user_id            TEXT NOT NULL CHECK (user_id <> ''),
    workspace_id       TEXT NOT NULL CHECK (workspace_id <> ''),
    name               TEXT NOT NULL DEFAULT '',
    ciphersuite        INTEGER NOT NULL,                  -- the MLS cipher suite its keys are for (1 or 3: Ed25519)
    signature_key      BYTEA NOT NULL UNIQUE,             -- the device's MLS signature public key
    credential         BYTEA NOT NULL,                    -- its MLS credential, as serialised (RFC 9420 section 5.3)
    added_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    approved_with      TEXT NOT NULL CHECK (approved_with IN ('passkey', 'device_key', 'chat_device')),
    approved_by_device TEXT REFERENCES chat_devices (id) ON DELETE SET NULL, -- the device that signed it in; NULL for the first
    revoked_at         TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_chat_devices_user ON chat_devices (user_id, added_at);

-- Key packages a device uploaded: one-time ones are handed out once (claimed_at), the device's last-resort one
-- (RFC 9420 section 16.8) whenever it has no one-time package left. At most 100 unclaimed per device.
CREATE TABLE IF NOT EXISTS chat_key_packages (
    id           BIGSERIAL PRIMARY KEY,
    device_id    TEXT NOT NULL REFERENCES chat_devices (id) ON DELETE CASCADE,
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    key_package  BYTEA NOT NULL,
    last_resort  BOOLEAN NOT NULL DEFAULT false,
    not_after    TIMESTAMPTZ NOT NULL,                -- the end of its lifetime: never handed out after it
    uploaded_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    claimed_at   TIMESTAMPTZ,
    claimed_by   TEXT
);
CREATE INDEX IF NOT EXISTS idx_chat_key_packages_open ON chat_key_packages (device_id, id) WHERE claimed_at IS NULL;

-- A person's device list version: moved by every device added or revoked, so the apps can tell a chat's members.
CREATE TABLE IF NOT EXISTS chat_device_lists (
    user_id    TEXT PRIMARY KEY CHECK (user_id <> ''),
    version    BIGINT NOT NULL DEFAULT 0,
    changed_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Each read of another person's devices, counted per caller for the rate limit; rows older than an hour are dropped.
CREATE TABLE IF NOT EXISTS chat_directory_reads (
    id           BIGSERIAL PRIMARY KEY,
    user_id      TEXT NOT NULL CHECK (user_id <> ''),
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    read_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_chat_directory_reads_user ON chat_directory_reads (user_id, read_at);
