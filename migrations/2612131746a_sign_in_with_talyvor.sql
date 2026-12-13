-- B68.58 — Sign in with Talyvor for other sites (an OpenID Connect provider). A business account's owner registers a
-- site: its name, its logo and the exact addresses a sign-in may return to. The site sends a person's browser to Lens,
-- which shows a code; the person scans it with their phone, sees what the site gets (their name, and whether they are
-- a checked adult) and what it never gets, and approves with a signature by their phone's chat device (Face ID). The
-- browser is then sent back with a code good once, for 60 seconds, that the site swaps with its PKCE verifier for an
-- ID token naming the person by a subject of that site's own. Real sites stay switched off until the privacy text
-- covers them: only test sites (every address on a loopback or reserved test host) work meanwhile.
CREATE TABLE IF NOT EXISTS sign_in_sites (
    id             TEXT PRIMARY KEY,                                  -- sis_…, the site's client id
    workspace_id   TEXT NOT NULL CHECK (workspace_id <> ''),          -- the business account that registered it
    name           TEXT NOT NULL CHECK (char_length(name) BETWEEN 1 AND 60),
    logo_url       TEXT NOT NULL DEFAULT '',
    redirect_uris  TEXT[] NOT NULL CHECK (cardinality(redirect_uris) BETWEEN 1 AND 10),
    test           BOOLEAN NOT NULL,                                  -- every address on a loopback or test host
    pairwise_salt  BYTEA NOT NULL,                                    -- this site's own subjects come from it
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    removed_at     TIMESTAMPTZ                                        -- removed by its owner: refused from then on
);
CREATE INDEX IF NOT EXISTS idx_sign_in_sites_workspace ON sign_in_sites (workspace_id, created_at);

CREATE TABLE IF NOT EXISTS sign_in_requests (
    id                 TEXT PRIMARY KEY,                              -- sir_…, in the code the phone scans
    site_id            TEXT NOT NULL REFERENCES sign_in_sites (id) ON DELETE CASCADE,
    workspace_id       TEXT NOT NULL CHECK (workspace_id <> ''),      -- the site's
    redirect_uri       TEXT NOT NULL,
    state              TEXT NOT NULL DEFAULT '',
    nonce              TEXT NOT NULL DEFAULT '',
    code_challenge     TEXT NOT NULL,                                 -- PKCE S256
    wait_hash          TEXT NOT NULL,                                 -- SHA-256 of the asking browser's own token
    device             TEXT NOT NULL DEFAULT '',                      -- the browser and computer that asked
    asked_from         TEXT NOT NULL DEFAULT '',                      -- the address it asked from, as Lens saw it
    asked_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at         TIMESTAMPTZ NOT NULL,
    user_id            TEXT,                                          -- the person who approved or refused it
    person_workspace   TEXT,
    approved_by_device TEXT REFERENCES chat_devices (id) ON DELETE SET NULL,
    decided_at         TIMESTAMPTZ,
    refused            BOOLEAN NOT NULL DEFAULT false,
    code_hash          TEXT UNIQUE,                                   -- SHA-256 of the code, once handed to the browser
    code_expires_at    TIMESTAMPTZ,
    code_used_at       TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_sign_in_requests_site ON sign_in_requests (site_id, expires_at);

CREATE TABLE IF NOT EXISTS sign_in_consents (
    user_id        TEXT NOT NULL CHECK (user_id <> ''),
    site_id        TEXT NOT NULL REFERENCES sign_in_sites (id) ON DELETE CASCADE,
    workspace_id   TEXT NOT NULL CHECK (workspace_id <> ''),          -- the person's
    first_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    removed_at     TIMESTAMPTZ,                                       -- the person removed the site, from You
    PRIMARY KEY (user_id, site_id)
);

CREATE TABLE IF NOT EXISTS sign_in_access_tokens (
    token_hash     TEXT PRIMARY KEY,                                  -- SHA-256 of the token: it reads userinfo only
    site_id        TEXT NOT NULL REFERENCES sign_in_sites (id) ON DELETE CASCADE,
    request_id     TEXT NOT NULL REFERENCES sign_in_requests (id) ON DELETE CASCADE, -- the code it was swapped for
    user_id        TEXT NOT NULL,
    workspace_id   TEXT NOT NULL CHECK (workspace_id <> ''),          -- the person's
    expires_at     TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sign_in_access_tokens_person ON sign_in_access_tokens (user_id, site_id);

-- A site is told "checked adult" only when the identity check confirmed a date of birth 18 years or more before it:
-- the check keeps that yes or no, never the date. A check made before this column existed is NULL: not a checked adult
-- until checked again.
ALTER TABLE workspace_verifications ADD COLUMN IF NOT EXISTS adult BOOLEAN;
