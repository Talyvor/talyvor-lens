-- B68.26 — a push for a new chat message that carries no content. A chat device may give Lens its push token (APNs
-- for an iPhone, FCM for an Android phone; '' is none) and turn chat pushes off. When a message it can read arrives,
-- Lens pushes it "New message" once, and not again until the device fetches (push_pending_at), so a burst is one push.
-- The app tells Lens which chats it muted, by the opaque MLS group id alone; a muted chat pushes nothing.
ALTER TABLE chat_devices ADD COLUMN IF NOT EXISTS push_platform TEXT NOT NULL DEFAULT '' CHECK (push_platform IN ('', 'ios', 'android'));
ALTER TABLE chat_devices ADD COLUMN IF NOT EXISTS push_token TEXT NOT NULL DEFAULT '';
ALTER TABLE chat_devices ADD COLUMN IF NOT EXISTS push_off BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE chat_devices ADD COLUMN IF NOT EXISTS push_pending_at TIMESTAMPTZ;

CREATE TABLE IF NOT EXISTS chat_muted_groups (
    device_id TEXT NOT NULL REFERENCES chat_devices (id) ON DELETE CASCADE,
    group_id  BYTEA NOT NULL REFERENCES chat_groups (group_id) ON DELETE CASCADE,
    PRIMARY KEY (device_id, group_id)
);
