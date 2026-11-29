-- B28.317: every approval keeps its decision record — who approved or declined it, and an optional note
-- (economy/agent_rules.go, WithDecision).
--
-- agent_approvals.decided_by:    who decided it, as the audit rows name a caller (storedanswers.OwnerOrRole):
--                                "jwt:user:<id>", with ":role:<role>" for a member deciding by their role, a key as
--                                "<method>:key:<id>", "agent:<id>" for an approver agent (B45.28); '' until decided, and
--                                on one decided before it was kept.
-- agent_approvals.decision_note: what the person deciding wrote for the record, up to 200 characters; '' when none. Kept
--                                for the workspace, never told to the agent (a decline's reason is deny_reason, B55.18).
ALTER TABLE agent_approvals
    ADD COLUMN IF NOT EXISTS decided_by TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS decision_note TEXT NOT NULL DEFAULT '' CHECK (char_length(decision_note) <= 200);
