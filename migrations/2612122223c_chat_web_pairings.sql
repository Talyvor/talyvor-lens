-- B68.55 — the web as a linked chat device, added by scanning with the phone. The web, signed in as the person, asks
-- for a pairing: a one-time id, valid 2 minutes, kept with the fresh MLS public key the web made for itself; the web
-- shows both in a QR code. The person's phone scans it, shows the device and where it asked from, and approves with a
-- signature by its own chat device over the pairing id and that key. Only then is the web a chat device of the
-- person's, of kind 'web'. A pairing is used once.
ALTER TABLE chat_devices ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'app' CHECK (kind IN ('app', 'web'));

CREATE TABLE IF NOT EXISTS chat_web_pairings (
    id                 TEXT PRIMARY KEY,                    -- cwp_…, the one-time id in the QR code
    user_id            TEXT NOT NULL CHECK (user_id <> ''),
    workspace_id       TEXT NOT NULL CHECK (workspace_id <> ''),
    ciphersuite        INTEGER NOT NULL,
    signature_key      BYTEA NOT NULL,                      -- the web's fresh MLS signature public key
    credential         BYTEA NOT NULL,                      -- its MLS credential, as serialised
    device             TEXT NOT NULL DEFAULT '',            -- the browser and computer it said it was (its User-Agent)
    asked_from         TEXT NOT NULL DEFAULT '',            -- the address it asked from, as Lens saw it
    asked_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at         TIMESTAMPTZ NOT NULL,
    used_at            TIMESTAMPTZ,                         -- set once, by the approval that linked it
    device_id          TEXT REFERENCES chat_devices (id) ON DELETE SET NULL, -- the web device it linked
    approved_by_device TEXT REFERENCES chat_devices (id) ON DELETE SET NULL  -- the phone's device that signed
);
CREATE INDEX IF NOT EXISTS idx_chat_web_pairings_user ON chat_web_pairings (user_id, asked_at);
