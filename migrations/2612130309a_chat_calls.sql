-- B68.49 — calls in Talyvor Chat. A call record keeps only the chat's opaque MLS group id, when the call started and
-- ended, and whether it was answered, for the apps to draw "Missed call" lines: never who called, who answered or the
-- room (that is made from the call's id, internal/calls.Server.Room). It goes with its chat.
CREATE TABLE IF NOT EXISTS chat_calls (
    id         TEXT PRIMARY KEY,
    group_id   BYTEA NOT NULL REFERENCES chat_groups (group_id) ON DELETE CASCADE,
    started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ended_at   TIMESTAMPTZ,
    answered   BOOLEAN NOT NULL DEFAULT false
);
CREATE INDEX IF NOT EXISTS idx_chat_calls_group ON chat_calls (group_id, started_at);

-- An iPhone rings through Apple's VoIP push, which has a token of its own (PushKit's); '' is none. An Android phone
-- rings on its chat push token (chat_devices.push_token).
ALTER TABLE chat_devices ADD COLUMN IF NOT EXISTS voip_token TEXT NOT NULL DEFAULT '';
