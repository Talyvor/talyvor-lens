-- B28.345 — a sandbox agent: one click gives the owner an agent funded with test money, marked as a sandbox.
--
-- sandbox_key is the owner's key for the click that made it: set only on a sandbox agent, so the agent reads
-- sandbox while it is not NULL, and the same click again finds the same agent instead of making a second one.
-- sandbox_currency and sandbox_amount_minor are what that click asked for, so the same key asking for anything else is
-- refused instead of answered with the first agent.

ALTER TABLE agent_accounts ADD COLUMN IF NOT EXISTS sandbox_key TEXT,
	ADD COLUMN IF NOT EXISTS sandbox_currency TEXT,
	ADD COLUMN IF NOT EXISTS sandbox_amount_minor BIGINT;
CREATE UNIQUE INDEX IF NOT EXISTS agent_accounts_sandbox_key ON agent_accounts (workspace_id, sandbox_key) WHERE sandbox_key IS NOT NULL;
