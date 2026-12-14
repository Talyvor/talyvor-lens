-- B68.100: one included answer covers every model call in its reply turn (economy/plan_answers.go).
--
-- included_answer_calls: Talyvor's line, one row per model call a reply turn made on its included answer (B68.94), so
--   a turn of tool steps (B68.88) takes one answer from the month however many calls it makes.
--   reservation_id:    the call's hold (lxc_reservations, included);
--   answer_ref:        the answer it was made on, plan_allowance_uses.ref (allowance answer): the turn's request id;
--   scoped_key_id:     the agent key the answer was taken for; no other key's call is included on it;
--   request_id:        the call's own request id;
--   bound_ulxc:        the hold's bound, the most Talyvor pays for the call;
--   talyvor_cost_ulxc: what the call cost Talyvor, the model's price up to its bound, written at its settle.
-- The answer's plan_allowance_uses.talyvor_cost_ulxc stays what the answer cost Talyvor: the sum of its calls'.
CREATE TABLE IF NOT EXISTS included_answer_calls (
    reservation_id    TEXT PRIMARY KEY,
    workspace_id      TEXT NOT NULL,
    answer_ref        TEXT NOT NULL,
    scoped_key_id     TEXT NOT NULL,
    request_id        TEXT,
    bound_ulxc        BIGINT NOT NULL CHECK (bound_ulxc >= 0),
    talyvor_cost_ulxc BIGINT CHECK (talyvor_cost_ulxc >= 0),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS included_answer_calls_answer ON included_answer_calls (answer_ref);
CREATE INDEX IF NOT EXISTS included_answer_calls_workspace ON included_answer_calls (workspace_id, created_at);

-- B68.94's one call per answer, kept on the answer's row, moves to its line here, so a hold made before this deploy
-- settles or releases as any other.
INSERT INTO included_answer_calls (reservation_id, workspace_id, answer_ref, scoped_key_id, request_id, bound_ulxc, talyvor_cost_ulxc, created_at)
SELECT u.reservation_id, u.workspace_id, u.ref, r.scoped_key_id, r.request_id, COALESCE(u.bound_ulxc, 0), u.talyvor_cost_ulxc, r.created_at
  FROM plan_allowance_uses u JOIN lxc_reservations r ON r.reservation_id = u.reservation_id
 WHERE u.allowance = 'answer' AND u.reservation_id IS NOT NULL
ON CONFLICT (reservation_id) DO NOTHING;
