-- B69.8 — tickets and booking codes kept in the plan, and the booked plan in the thread (internal/economy/booking_tickets.go).
--
-- A booked item keeps the service's booking code sealed under LENS_PROVIDER_SECRET_KEK in code_sealed, never in the
-- clear: booking_code is cleared from now on, and the codes booked before this are sealed by SealBookingCodes when
-- Lens starts. booked_at places the booking in the agent's thread.
ALTER TABLE service_bookings ADD COLUMN IF NOT EXISTS code_sealed JSONB;
ALTER TABLE service_bookings ADD COLUMN IF NOT EXISTS booked_at TIMESTAMPTZ;
UPDATE service_bookings SET booked_at = updated_at WHERE status = 'booked' AND booked_at IS NULL;

-- booking_tickets: the ticket files a service issued for a booking, each sealed under LENS_PROVIDER_SECRET_KEK and bound
-- to its workspace, booking and ticket. In the clear only the first name of the traveller it is in the name of, and the
-- file's name, type and size. Read by the workspace's owner only.
CREATE TABLE IF NOT EXISTS booking_tickets (
    id           TEXT PRIMARY KEY CHECK (id ~ '^tkt_[a-z0-9]{1,40}$'),
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    booking_id   TEXT NOT NULL REFERENCES service_bookings (id) ON DELETE CASCADE,
    holder       TEXT NOT NULL DEFAULT '',
    file_name    TEXT NOT NULL CHECK (file_name <> ''),
    content_type TEXT NOT NULL CHECK (content_type IN ('application/pdf', 'image/png', 'application/vnd.apple.pkpass')),
    size_bytes   INT NOT NULL CHECK (size_bytes > 0 AND size_bytes <= 2097152),
    file_sealed  JSONB NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_booking_tickets_booking ON booking_tickets (workspace_id, booking_id);
CREATE INDEX IF NOT EXISTS idx_service_bookings_thread ON service_bookings (workspace_id, agent_id, booked_at) WHERE status = 'booked';

-- A plan's item its service booked is "booked"; the plan is booked once every chosen item is.
ALTER TABLE plan_items DROP CONSTRAINT IF EXISTS plan_items_state_check;
ALTER TABLE plan_items ADD CONSTRAINT plan_items_state_check CHECK (state IN ('option', 'shortlisted', 'chosen', 'booked'));
UPDATE plan_items i SET state = 'booked' FROM service_bookings b
    WHERE b.workspace_id = i.workspace_id AND b.plan_id = i.plan_id AND b.plan_item_id = i.id AND b.status = 'booked' AND i.state = 'chosen';
UPDATE plans p SET status = 'booked', updated_at = now()
    WHERE p.status IN ('draft', 'shared')
      AND EXISTS (SELECT 1 FROM plan_items i WHERE i.plan_id = p.id AND i.workspace_id = p.workspace_id AND i.state = 'booked')
      AND NOT EXISTS (SELECT 1 FROM plan_items i WHERE i.plan_id = p.id AND i.workspace_id = p.workspace_id AND i.state = 'chosen');
