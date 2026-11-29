-- B41.110: an agent's country and currency rules — what becomes of its payments to saved payees outside Talyvor by
-- the payee's country (payee_countries: an ISO 3166 code, 'EU' or '*') and the currency its account is in
-- (payee_currencies: GBP, EUR, USD, USDC or '*'), each 'allow', 'ask' (held for a person's approval) or 'block'
-- (economy/payee_places.go). An empty object is no rule.
ALTER TABLE agent_rules
    ADD COLUMN IF NOT EXISTS payee_countries JSONB NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(payee_countries) = 'object'),
    ADD COLUMN IF NOT EXISTS payee_currencies JSONB NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(payee_currencies) = 'object');
