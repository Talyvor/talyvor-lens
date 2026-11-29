-- B41.109: an agent's quiet hours — every payment it starts between quiet_from and quiet_until, 'HH:MM' in the rules'
-- timezone, waits for the owner's approval (economy/agent_rules.go). quiet_until is exclusive, and earlier than
-- quiet_from means the hours cross midnight. Both NULL: no quiet hours.
ALTER TABLE agent_rules
    ADD COLUMN IF NOT EXISTS quiet_from TEXT CHECK (quiet_from ~ '^([01][0-9]|2[0-3]):[0-5][0-9]$'),
    ADD COLUMN IF NOT EXISTS quiet_until TEXT CHECK (quiet_until ~ '^([01][0-9]|2[0-3]):[0-5][0-9]$');

DO $$ BEGIN
    ALTER TABLE agent_rules ADD CONSTRAINT agent_rules_quiet_hours_pair CHECK ((quiet_from IS NULL) = (quiet_until IS NULL));
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
