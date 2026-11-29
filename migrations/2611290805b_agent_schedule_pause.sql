-- B28.347 — a scheduled payment can be paused and resumed, not only stopped.
--
-- paused: the owner paused it; its ticks are not run while it is (no payment, no run row). Resumed, it starts again at
--         its next tick still to come on its cadence: the ticks it missed while paused are never paid.
ALTER TABLE agent_payment_schedules ADD COLUMN IF NOT EXISTS paused BOOLEAN NOT NULL DEFAULT false;
DROP INDEX IF EXISTS idx_agent_payment_schedules_due;
CREATE INDEX IF NOT EXISTS idx_agent_payment_schedules_due ON agent_payment_schedules (next_run_at) WHERE active AND NOT paused;
