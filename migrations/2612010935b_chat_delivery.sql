-- B68.22 — the delivery service for encrypted chats: Lens stores and forwards MLS (RFC 9420) messages it cannot open.
-- It keeps each group's epoch and its member devices, following them from the Add and Remove proposals a Commit names
-- in its public part, a message per sequence number until every member device has fetched it or 30 days pass, and
-- each Welcome in the mailbox of the device it is for. A group belongs to no workspace: its members are devices, each a
-- person's (chat_devices), and a group goes when its last member device does.
CREATE TABLE IF NOT EXISTS chat_groups (
    group_id   BYTEA PRIMARY KEY CHECK (octet_length(group_id) BETWEEN 1 AND 255), -- the MLS group id, opaque
    epoch      BIGINT NOT NULL DEFAULT 0,
    last_seq   BIGINT NOT NULL DEFAULT 0,                                            -- the last message's sequence number
    created_by TEXT REFERENCES chat_devices (id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- A device's membership of a group: its leaf in the group's tree, from the epoch it joined to the one it left. It
-- fetches the messages after joined_seq, up to left_seq once it left; fetched_seq is how far it has fetched.
CREATE TABLE IF NOT EXISTS chat_group_members (
    group_id     BYTEA NOT NULL REFERENCES chat_groups (group_id) ON DELETE CASCADE,
    device_id    TEXT NOT NULL REFERENCES chat_devices (id) ON DELETE CASCADE,
    leaf_index   BIGINT NOT NULL CHECK (leaf_index >= 0),
    joined_epoch BIGINT NOT NULL,
    joined_seq   BIGINT NOT NULL,
    fetched_seq  BIGINT NOT NULL,
    left_epoch   BIGINT,
    left_seq     BIGINT,
    PRIMARY KEY (group_id, device_id, joined_epoch)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_chat_group_members_leaf ON chat_group_members (group_id, leaf_index) WHERE left_epoch IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_chat_group_members_live ON chat_group_members (group_id, device_id) WHERE left_epoch IS NULL;
CREATE INDEX IF NOT EXISTS idx_chat_group_members_device ON chat_group_members (device_id);

-- The messages: handshake (a proposal or a Commit, in the clear) or application (encrypted), up to 64 KB each.
CREATE TABLE IF NOT EXISTS chat_messages (
    group_id      BYTEA NOT NULL REFERENCES chat_groups (group_id) ON DELETE CASCADE,
    seq           BIGINT NOT NULL,
    sender_device TEXT REFERENCES chat_devices (id) ON DELETE SET NULL,
    epoch         BIGINT NOT NULL,
    kind          TEXT NOT NULL CHECK (kind IN ('handshake', 'application')),
    ciphertext    BYTEA NOT NULL CHECK (octet_length(ciphertext) BETWEEN 1 AND 65536),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (group_id, seq)
);
CREATE INDEX IF NOT EXISTS idx_chat_messages_created ON chat_messages (created_at);

-- Proposals sent in the group's current epoch, by their reference, for a Commit to name; gone when the epoch moves.
CREATE TABLE IF NOT EXISTS chat_group_proposals (
    group_id     BYTEA NOT NULL REFERENCES chat_groups (group_id) ON DELETE CASCADE,
    epoch        BIGINT NOT NULL,
    proposal_ref BYTEA NOT NULL,
    message      BYTEA NOT NULL,
    PRIMARY KEY (group_id, proposal_ref)
);

-- Each device's mailbox of Welcomes, kept until the device fetches past them or 30 days pass.
CREATE TABLE IF NOT EXISTS chat_welcomes (
    id         BIGSERIAL PRIMARY KEY,
    device_id  TEXT NOT NULL REFERENCES chat_devices (id) ON DELETE CASCADE,
    group_id   BYTEA NOT NULL REFERENCES chat_groups (group_id) ON DELETE CASCADE,
    welcome    BYTEA NOT NULL CHECK (octet_length(welcome) BETWEEN 1 AND 262144),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_chat_welcomes_device ON chat_welcomes (device_id, id);

-- Each device's calls to the delivery service in a minute, for its rate limit; rows older than an hour are dropped.
CREATE TABLE IF NOT EXISTS chat_delivery_calls (
    device_id TEXT NOT NULL REFERENCES chat_devices (id) ON DELETE CASCADE,
    minute    TIMESTAMPTZ NOT NULL,
    calls     INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (device_id, minute)
);
