-- B69.1 — services an agent can hold: a connection to a service, with the abilities its owner granted and its own
-- limit for one booking (internal/economy/agent_services.go).
--
-- service_providers is Lens's list of services, the same for every workspace: its kind, its door (through Talyvor, the
-- owner's own account there, or a business on Talyvor), the abilities it offers, test or live, and whether it is open
-- (live) or has no door for agents yet (not_yet). Seeded with the Sandbox test service (B69.2) and the known doors as
-- not_yet; a door opens when its adapter and its owner's key exist.
CREATE TABLE IF NOT EXISTS service_providers (
    id         TEXT PRIMARY KEY CHECK (id ~ '^[a-z0-9_]{1,40}$'),
    name       TEXT NOT NULL CHECK (name <> ''),
    kind       TEXT NOT NULL CHECK (kind IN ('stays', 'flights', 'events', 'tables', 'other')),
    door       TEXT NOT NULL CHECK (door IN ('talyvor', 'own_account', 'business')),
    abilities  TEXT[] NOT NULL CHECK (abilities <@ ARRAY['search', 'book', 'change', 'cancel']::TEXT[] AND 'search' = ANY (abilities)),
    mode       TEXT NOT NULL CHECK (mode IN ('test', 'live')),
    status     TEXT NOT NULL CHECK (status IN ('live', 'not_yet')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

INSERT INTO service_providers (id, name, kind, door, abilities, mode, status) VALUES
    ('sandbox', 'Sandbox test service', 'other', 'talyvor', ARRAY['search', 'book', 'change', 'cancel'], 'test', 'live'),
    ('duffel', 'Duffel', 'flights', 'talyvor', ARRAY['search', 'book', 'change', 'cancel'], 'live', 'not_yet'),
    ('ticketmaster', 'Ticketmaster', 'events', 'talyvor', ARRAY['search'], 'live', 'not_yet')
ON CONFLICT (id) DO NOTHING;

-- An agent's connections. A change revokes the row in force and writes a new one, so the history stays; at most one
-- row per agent and service is in force (revoked_at IS NULL).
CREATE TABLE IF NOT EXISTS agent_services (
    id           BIGSERIAL PRIMARY KEY,
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    agent_id     TEXT NOT NULL REFERENCES agent_accounts (id) ON DELETE CASCADE,
    provider_id  TEXT NOT NULL REFERENCES service_providers (id),
    abilities    TEXT[] NOT NULL CHECK (abilities <@ ARRAY['search', 'book', 'change', 'cancel']::TEXT[] AND cardinality(abilities) > 0),
    limit_minor  BIGINT NOT NULL CHECK (limit_minor > 0),
    currency     TEXT NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at   TIMESTAMPTZ
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_services_in_force ON agent_services (workspace_id, agent_id, provider_id) WHERE revoked_at IS NULL;

-- "Tell me when": one row per workspace and service that has no door yet.
CREATE TABLE IF NOT EXISTS service_tell_me_when (
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    provider_id  TEXT NOT NULL REFERENCES service_providers (id),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, provider_id)
);

-- A service the agent showed its owner to connect, as a card in its thread (MCP service_suggest_connect). It names a
-- service from the list above and grants nothing; the card is drawn from the list, never from the agent's words.
CREATE TABLE IF NOT EXISTS agent_service_suggestions (
    id           BIGSERIAL PRIMARY KEY,
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    agent_id     TEXT NOT NULL REFERENCES agent_accounts (id) ON DELETE CASCADE,
    provider_id  TEXT NOT NULL REFERENCES service_providers (id),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_agent_service_suggestions_thread ON agent_service_suggestions (workspace_id, agent_id, created_at, id);
