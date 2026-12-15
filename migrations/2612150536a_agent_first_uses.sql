-- B28.336: the first use of a new model, provider, payee or merchant waits for the owner (economy/agent_first_uses.go).
-- agent_first_uses is what each agent has used, one row per thing: the provider and the model of a request, the payee or
-- merchant of a payment the rules let through, recorded in the movement's transaction whether or not the rule is on.
-- With approve_first_use on, a movement using one the agent has no row for files an approval (rule first_model,
-- first_provider, first_payee or first_merchant) and posts nothing until the owner approves. Models are named as the
-- per-model caps name them (lower-case, no dated suffix); payees and merchants by their payee id.
CREATE TABLE IF NOT EXISTS agent_first_uses (
    workspace_id TEXT NOT NULL,
    agent_id     TEXT NOT NULL,
    kind         TEXT NOT NULL CHECK (kind IN ('model', 'provider', 'payee', 'merchant')),
    name         TEXT NOT NULL CHECK (name <> ''),
    ref          TEXT NOT NULL DEFAULT '',            -- the movement that first used it
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (agent_id, kind, name)
);
CREATE INDEX IF NOT EXISTS idx_agent_first_uses_workspace ON agent_first_uses (workspace_id);

-- What the agents used before this: the models their postings name and the payees their payments paid. Providers were
-- never recorded, so an agent's first request to a provider after this is its first use of it.
INSERT INTO agent_first_uses (workspace_id, agent_id, kind, name, ref, created_at)
SELECT workspace_id, substr(account, 7), 'model', model, min(ref), min(created_at) FROM agent_postings
 WHERE account LIKE 'agent:%' AND model IS NOT NULL AND model <> '' AND kind IN ('hold', 'spend')
 GROUP BY workspace_id, substr(account, 7), model
ON CONFLICT DO NOTHING;
INSERT INTO agent_first_uses (workspace_id, agent_id, kind, name, ref, created_at)
SELECT workspace_id, agent_id, CASE payee_kind WHEN 'merchant' THEN 'merchant' ELSE 'payee' END, payee_ids[1], min(ref), min(created_at)
  FROM agent_payee_payments WHERE COALESCE(payee_ids[1], '') <> ''
 GROUP BY workspace_id, agent_id, 3, payee_ids[1]
ON CONFLICT DO NOTHING;

-- The rule, off unless set (NULL is off), and the provider an approval's request asked, which a first_provider approval names.
ALTER TABLE agent_rules ADD COLUMN IF NOT EXISTS approve_first_use BOOLEAN;
ALTER TABLE agent_approvals ADD COLUMN IF NOT EXISTS provider TEXT NOT NULL DEFAULT '';
