-- B68.40 — a Room's messages move onto an encrypted group (Talyvor Chat Phase 3).
--
-- A room gets at most one encrypted group, made by its owner's device, and a group belongs to at most one room. Its
-- people follow the room's: a member's person (room_members.user_id) is added by an admin Commit from the room's owner
-- or an editor, and one who leaves the room reads nothing more from the group. The room's plain-text messages stay as
-- they are and are no longer shown.
ALTER TABLE rooms ADD COLUMN IF NOT EXISTS chat_group_id BYTEA UNIQUE REFERENCES chat_groups (group_id) ON DELETE SET NULL;

-- A member reports an encrypted message by sending Lens its plaintext: the group's sequence number it came at and
-- the text the member's app sent, and nothing else. message_id is 'mls:<seq>' for such a report.
ALTER TABLE room_reports ADD COLUMN IF NOT EXISTS group_seq BIGINT;
ALTER TABLE room_reports ADD COLUMN IF NOT EXISTS reported_text TEXT CHECK (reported_text IS NULL OR char_length(reported_text) <= 4000);
