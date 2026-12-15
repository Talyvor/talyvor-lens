-- B28.337: a ceiling on what all of a workspace's agents together may spend in a month (economy/agent_fleet_ceiling.go).
-- One row per workspace that set one. Every hold, debit and payment of any of its agents is judged against what all of
-- them have spent since the start of the month (UTC), as the agents' own monthly limits count it: one that would take
-- them past the ceiling is refused and writes nothing, and the one that reaches it pauses every agent
-- (agent_workspace_pauses). Clearing it deletes the row.
CREATE TABLE IF NOT EXISTS agent_fleet_ceilings (
    workspace_id         TEXT PRIMARY KEY,
    monthly_ceiling_ulxc BIGINT NOT NULL CHECK (monthly_ceiling_ulxc > 0),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
