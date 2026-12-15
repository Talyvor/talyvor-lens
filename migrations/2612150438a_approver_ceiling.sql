-- B28.316: an approver can approve only up to a ceiling (economy/approver_ceiling.go).
--
-- workspace_roles.approval_ceiling_minor:    the most a person in this role may approve, in approval_ceiling_currency's
--                                            minor units; 0 with no ceiling, as every role had before.
-- workspace_roles.approval_ceiling_currency: GBP, EUR, USD or USDC; '' with no ceiling.
ALTER TABLE workspace_roles
    ADD COLUMN IF NOT EXISTS approval_ceiling_minor BIGINT NOT NULL DEFAULT 0 CHECK (approval_ceiling_minor >= 0),
    ADD COLUMN IF NOT EXISTS approval_ceiling_currency TEXT NOT NULL DEFAULT '' CHECK (approval_ceiling_currency IN ('', 'GBP', 'EUR', 'USD', 'USDC'));
