-- B68.94: each plan includes agent answers a month (economy/plan_answers.go, plans.AnswersIncluded).
--
-- plan_allowance_uses takes a fourth allowance, answer: one row per reply turn (in an agent's thread or a chat) that
-- took one of the month's included answers, its ref the turn's request id, currency LXC and amount 1. While it is
-- held, the turn's model call is Talyvor's: the agent's hold and settle move no money, and the row keeps
--   reservation_id:    the one hold the turn's call took as an included answer (one call per answer);
--   bound_ulxc:        that hold's bound, the most Talyvor pays for it;
--   talyvor_cost_ulxc: what the answer cost Talyvor, the model's price for it, written at its settle.
-- So what included answers cost is one query: the sum of talyvor_cost_ulxc over the answer rows (one given back after
-- its call was served cost Talyvor all the same).
ALTER TABLE plan_allowance_uses DROP CONSTRAINT IF EXISTS plan_allowance_uses_allowance_check;
ALTER TABLE plan_allowance_uses ADD CONSTRAINT plan_allowance_uses_allowance_check
    CHECK (allowance IN ('fx', 'local', 'international', 'answer'));
ALTER TABLE plan_allowance_uses DROP CONSTRAINT IF EXISTS plan_allowance_uses_currency_check;
ALTER TABLE plan_allowance_uses ADD CONSTRAINT plan_allowance_uses_currency_check
    CHECK (currency IN ('GBP', 'EUR', 'USD', 'USDC', 'LXC'));
ALTER TABLE plan_allowance_uses ADD COLUMN IF NOT EXISTS reservation_id TEXT;
ALTER TABLE plan_allowance_uses ADD COLUMN IF NOT EXISTS bound_ulxc BIGINT CHECK (bound_ulxc >= 0);
ALTER TABLE plan_allowance_uses ADD COLUMN IF NOT EXISTS talyvor_cost_ulxc BIGINT CHECK (talyvor_cost_ulxc >= 0);
CREATE UNIQUE INDEX IF NOT EXISTS plan_allowance_uses_reservation ON plan_allowance_uses (reservation_id) WHERE reservation_id IS NOT NULL;

-- An included answer's hold: it holds nothing of the workspace's or the agent's (held_ulxc 0, so every sum of open
-- holds is unchanged) and its settle charges nothing (settled_ulxc 0).
ALTER TABLE lxc_reservations ADD COLUMN IF NOT EXISTS included BOOLEAN NOT NULL DEFAULT false;
-- An agent's pace counts its included answers' calls too, which post nothing (economy.agentRequestsSince).
CREATE INDEX IF NOT EXISTS idx_lxc_reservations_included ON lxc_reservations (scoped_key_id, created_at) WHERE included;
