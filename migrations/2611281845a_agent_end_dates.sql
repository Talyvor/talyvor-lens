-- B28.311 — an agent can be given an end date.
--
-- ends_at:  when the agent ends, set by its owner; NULL is none. From then on every movement of its own is refused
--           (refuseIfPaused), whether or not the sweep has run yet.
-- ended_at: when the sweep ended it: paused, its Know Your Agent credential revoked and its whole balance back to the
--           workspace in one withdraw entry. A new end date clears it.
ALTER TABLE agent_accounts ADD COLUMN IF NOT EXISTS ends_at TIMESTAMPTZ;
ALTER TABLE agent_accounts ADD COLUMN IF NOT EXISTS ended_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_agent_accounts_ends_at ON agent_accounts (ends_at) WHERE ends_at IS NOT NULL AND archived_at IS NULL;
-- end_left: what the sweep could not move at the end date — a currency account it could not send back, or the crypto
--           wallet only the person's passkey sweeps — for its owner to move. A new end date clears it.
ALTER TABLE agent_accounts ADD COLUMN IF NOT EXISTS end_left JSONB;
