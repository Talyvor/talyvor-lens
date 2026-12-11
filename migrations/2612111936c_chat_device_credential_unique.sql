-- B50.72 — a chat device's MLS credential is its own: no second device, live or revoked, of any person may register
-- one another device already holds, so nobody can put their key under an identity copied from the directory. Lens
-- takes only a basic credential in its shortest form (internal/mlskeys ReadCredential), so the same identity is the
-- same bytes and one unique index on the credential keeps each identity to one device.
--
-- Any duplicates already stored are found first: of the devices sharing a credential the oldest keeps it, and each
-- later one is revoked at once as RevokeChatDevice does (its unclaimed key packages go, its person's device list
-- version moves) and marked credential_shared_before, which leaves it out of the index. A new registration of that
-- credential still meets the oldest device and is refused.
ALTER TABLE chat_devices ADD COLUMN IF NOT EXISTS credential_shared_before BOOLEAN NOT NULL DEFAULT false;

CREATE TEMPORARY TABLE b5072_later ON COMMIT DROP AS
SELECT id, user_id, revoked_at IS NULL AS was_live
FROM (SELECT id, user_id, revoked_at,
             row_number() OVER (PARTITION BY credential ORDER BY added_at, id) AS n
      FROM chat_devices WHERE NOT credential_shared_before) d
WHERE n > 1;

UPDATE chat_devices c SET credential_shared_before = true, revoked_at = COALESCE(c.revoked_at, now())
FROM b5072_later l WHERE c.id = l.id;

DELETE FROM chat_key_packages p USING b5072_later l WHERE p.device_id = l.id AND l.was_live AND p.claimed_at IS NULL;

INSERT INTO chat_device_lists (user_id, version)
SELECT DISTINCT user_id, 1 FROM b5072_later WHERE was_live
ON CONFLICT (user_id) DO UPDATE SET version = chat_device_lists.version + 1, changed_at = now();

CREATE UNIQUE INDEX IF NOT EXISTS uq_chat_devices_credential ON chat_devices (credential) WHERE NOT credential_shared_before;
