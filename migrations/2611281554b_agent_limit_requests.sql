-- 2611281554b_agent_limit_requests.sql — B28.319: an agent asks, through MCP, for a higher daily limit.
--
-- agent_rules_proposals gains the agent's own request: filed_by 'agent', the daily limit it asks for in its rules'
-- currency (daily_limit_minor) and why (reason). Nothing applies until a person approves it through
-- POST …/rules/proposals/{id}/approve, signed as any raise is; then it raises the daily limit of the rules in force at
-- that moment and nothing else. A person may decline it instead (status 'declined'). An agent has one request waiting
-- at a time.
ALTER TABLE agent_rules_proposals
    ADD COLUMN IF NOT EXISTS filed_by          TEXT NOT NULL DEFAULT 'owner' CHECK (filed_by IN ('owner', 'agent')),
    ADD COLUMN IF NOT EXISTS daily_limit_minor BIGINT CHECK (daily_limit_minor > 0),
    ADD COLUMN IF NOT EXISTS reason            TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS declined_at       TIMESTAMPTZ;
ALTER TABLE agent_rules_proposals DROP CONSTRAINT IF EXISTS agent_rules_proposals_status_check;
ALTER TABLE agent_rules_proposals ADD CONSTRAINT agent_rules_proposals_status_check
    CHECK (status IN ('pending', 'applied', 'declined'));
CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_rules_proposals_agent_request ON agent_rules_proposals (agent_id)
    WHERE status = 'pending' AND filed_by = 'agent';
