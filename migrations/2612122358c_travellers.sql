-- B69.7 — traveller details, locked and sent only to the service at booking (internal/economy/travellers.go).
--
-- travellers: the people a workspace books for. Everything about them is sealed under LENS_PROVIDER_SECRET_KEK
-- (internal/envelope) in details_sealed; only what the apps and the agent may show is kept in the clear: the first
-- name, and the passport number's last two characters ("Passport on file, ends 42"). Deleting a traveller deletes
-- this row and with it the only copy of the details.
CREATE TABLE IF NOT EXISTS travellers (
    id             TEXT PRIMARY KEY CHECK (id ~ '^trv_[a-z0-9]{1,40}$'),
    workspace_id   TEXT NOT NULL CHECK (workspace_id <> ''),
    first_name     TEXT NOT NULL CHECK (first_name <> ''),
    passport_ends  TEXT NOT NULL DEFAULT '' CHECK (passport_ends ~ '^[A-Z0-9]{0,2}$'),
    on_file        TEXT[] NOT NULL DEFAULT '{}',              -- which details are kept, never what they are
    details_sealed JSONB NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_travellers_workspace ON travellers (workspace_id, created_at);

-- traveller_sends: which service received which traveller's details, for which plan, and when ("Who received
-- them"). It holds the traveller's first name and the service, never the details. It outlives the traveller, so the
-- owner still sees who holds a copy after deleting them.
CREATE TABLE IF NOT EXISTS traveller_sends (
    id             BIGSERIAL PRIMARY KEY,
    workspace_id   TEXT NOT NULL CHECK (workspace_id <> ''),
    traveller_id   TEXT NOT NULL,
    traveller_name TEXT NOT NULL,
    provider_id    TEXT NOT NULL,
    service_name   TEXT NOT NULL,
    plan_id        TEXT NOT NULL,
    plan_title     TEXT NOT NULL DEFAULT '',
    booking_id     TEXT NOT NULL,
    sent_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (booking_id, traveller_id)
);
CREATE INDEX IF NOT EXISTS idx_traveller_sends_workspace ON traveller_sends (workspace_id, sent_at DESC);

-- The travellers a booking is made for, by id: their details are opened only when the service is asked.
ALTER TABLE service_bookings ADD COLUMN IF NOT EXISTS traveller_ids TEXT[] NOT NULL DEFAULT '{}';
