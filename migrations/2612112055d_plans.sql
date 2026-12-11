-- B69.3 — plans and their items (internal/economy/agent_plans.go).
--
-- service_search_options keeps what each agent's own search of a service answered (B69.2), one row per agent, service
-- and reference, the latest answer winning. An agent adds an option to a plan only by a reference its own search
-- answered, and the item is copied from this row, never from the agent's words.
CREATE TABLE IF NOT EXISTS service_search_options (
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    agent_id     TEXT NOT NULL REFERENCES agent_accounts (id) ON DELETE CASCADE,
    provider_id  TEXT NOT NULL REFERENCES service_providers (id),
    ref          TEXT NOT NULL CHECK (ref <> ''),
    option       JSONB NOT NULL,
    searched_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, agent_id, provider_id, ref)
);

-- A plan an agent makes for its owner: a title, how many people it is for, and where it stands. No money moves in
-- stage 1; shared, booked and cancelled come with B69.4 and B69.6.
CREATE TABLE IF NOT EXISTS plans (
    id           TEXT PRIMARY KEY CHECK (id ~ '^pln_[a-z0-9]{1,40}$'),
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    agent_id     TEXT NOT NULL REFERENCES agent_accounts (id) ON DELETE CASCADE,
    title        TEXT NOT NULL CHECK (title <> '' AND char_length(title) <= 120),
    people       INT NOT NULL DEFAULT 1 CHECK (people BETWEEN 1 AND 20),
    status       TEXT NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'shared', 'booked', 'cancelled')),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_plans_agent ON plans (workspace_id, agent_id, created_at, id);

-- A plan's items, each copied from an option its agent's search answered: the service, its reference, the kind, the
-- day, the title, the price as quoted (null: the service gave no full price, "Pay there"), the cancellation terms, how
-- long the price holds, the picture, and whether it is an option, shortlisted or chosen. One item per reference.
CREATE TABLE IF NOT EXISTS plan_items (
    id                BIGSERIAL PRIMARY KEY,
    plan_id           TEXT NOT NULL REFERENCES plans (id) ON DELETE CASCADE,
    workspace_id      TEXT NOT NULL CHECK (workspace_id <> ''),
    provider_id       TEXT NOT NULL REFERENCES service_providers (id),
    ref               TEXT NOT NULL CHECK (ref <> ''),
    kind              TEXT NOT NULL,
    day               DATE,
    title             TEXT NOT NULL,
    place             TEXT NOT NULL DEFAULT '',
    starts_at         TIMESTAMPTZ,
    ends_at           TIMESTAMPTZ,
    price_minor       BIGINT CHECK (price_minor >= 0),
    currency          TEXT CHECK (currency ~ '^[A-Z]{3}$'),
    cancellable_until TIMESTAMPTZ,
    holds_until       TIMESTAMPTZ,
    picture_url       TEXT NOT NULL DEFAULT '',
    source            TEXT NOT NULL DEFAULT '',
    test              BOOLEAN NOT NULL DEFAULT false,
    state             TEXT NOT NULL DEFAULT 'option' CHECK (state IN ('option', 'shortlisted', 'chosen')),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((price_minor IS NULL) = (currency IS NULL)),
    UNIQUE (plan_id, provider_id, ref)
);
CREATE INDEX IF NOT EXISTS idx_plan_items_thread ON plan_items (workspace_id, plan_id, created_at, id);
