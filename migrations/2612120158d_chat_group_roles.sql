-- B68.37 — encrypted groups with admins (Talyvor Chat Phase 3). A chat's people, each with a live device in its MLS
-- group, hold a role: admin or member. The person who makes a chat is its first admin. Only an admin's device commits
-- adding or removing another person, or changes a role; anyone leaves, and the last admin leaving makes the
-- longest-standing person admin. At most 250 people. A chat's name and picture are ciphertext the members' app seals:
-- Lens keeps them opaque. Every add, remove and role change is kept as a membership event the apps draw as a line.
ALTER TABLE chat_groups ADD COLUMN IF NOT EXISTS name_sealed BYTEA CHECK (octet_length(name_sealed) BETWEEN 1 AND 1024);
ALTER TABLE chat_groups ADD COLUMN IF NOT EXISTS picture_sealed BYTEA CHECK (octet_length(picture_sealed) BETWEEN 1 AND 65536);

-- A chat's people and their roles: user_id is the person's account, never shown (the apps see their chat profile's
-- id). granted_by is who gave the role, NULL when Lens made the longest-standing person admin.
CREATE TABLE IF NOT EXISTS chat_group_roles (
    group_id   BYTEA NOT NULL REFERENCES chat_groups (group_id) ON DELETE CASCADE,
    user_id    TEXT NOT NULL CHECK (user_id <> ''),
    role       TEXT NOT NULL CHECK (role IN ('admin', 'member')),
    granted_by TEXT,
    granted_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    joined_at  TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (group_id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_chat_group_roles_user ON chat_group_roles (user_id);

-- Who was added, removed or left, and whose role changed, by whom: actor_id NULL is Lens. seq is the message it came
-- with (a Commit), or the chat's last when it came alone (a role change). Kept as long as the chat's messages are.
CREATE TABLE IF NOT EXISTS chat_group_events (
    id         BIGSERIAL PRIMARY KEY,
    group_id   BYTEA NOT NULL REFERENCES chat_groups (group_id) ON DELETE CASCADE,
    seq        BIGINT NOT NULL,
    kind       TEXT NOT NULL CHECK (kind IN ('added', 'removed', 'left', 'made_admin', 'made_member')),
    actor_id   TEXT,
    subject_id TEXT NOT NULL CHECK (subject_id <> ''),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_chat_group_events_group ON chat_group_events (group_id, id);
CREATE INDEX IF NOT EXISTS idx_chat_group_events_created ON chat_group_events (created_at);

-- The chats made before this: their people from their live devices, the one whose device joined first their admin.
INSERT INTO chat_group_roles (group_id, user_id, role)
SELECT DISTINCT m.group_id, d.user_id,
       CASE WHEN d.user_id = (SELECT d2.user_id FROM chat_group_members m2 JOIN chat_devices d2 ON d2.id = m2.device_id
                              WHERE m2.group_id = m.group_id AND m2.left_epoch IS NULL
                              ORDER BY m2.joined_seq, m2.leaf_index LIMIT 1)
            THEN 'admin' ELSE 'member' END
FROM chat_group_members m JOIN chat_devices d ON d.id = m.device_id
WHERE m.left_epoch IS NULL
ON CONFLICT (group_id, user_id) DO NOTHING;
