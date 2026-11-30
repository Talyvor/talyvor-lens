-- B30.149 — every account holder is screened against the sanctions lists: the name an account is opened with, and
-- again the name, company, directors and people with significant control its identity or company check is asked for.
--
-- A match opens a compliance case about the account (subject_kind 'account', subject_id the workspace), held for an
-- operator. An exact one also holds the account — it can sign in and read, and moves no money — until the operator
-- releases the case; a close one only asks the operator to look. The hold is read from the cases themselves
-- (internal/screening AccountHeld), so there is no second record of it to fall out of step.
ALTER TABLE compliance_cases DROP CONSTRAINT IF EXISTS compliance_cases_subject_kind_check;
ALTER TABLE compliance_cases ADD CONSTRAINT compliance_cases_subject_kind_check
    CHECK (subject_kind IN ('payee', 'payment', 'workspace', 'account'));

-- The account holders still to screen: those whose account opened, or whose check was asked, while the lists were out
-- of date or could not be read — they are screened as soon as the lists are fresh again — and, once, every account
-- that exists today (below). A row goes when its name has been screened. Only the name is kept: never a date of birth.
CREATE TABLE IF NOT EXISTS account_screenings_pending (
    workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
    name         TEXT NOT NULL CHECK (name <> ''),
    country      TEXT NOT NULL DEFAULT '',
    queued_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, name)
);

-- The one run over every account that exists today: the name each was opened with (an account opened without one is
-- named by its id, which is no one's name) and the name each passed identity or company check verified.
INSERT INTO account_screenings_pending (workspace_id, name)
SELECT id, btrim(name) FROM workspaces WHERE btrim(name) <> '' AND btrim(name) <> id
ON CONFLICT DO NOTHING;
INSERT INTO account_screenings_pending (workspace_id, name, country)
SELECT DISTINCT ON (workspace_id, btrim(verified_name)) workspace_id, btrim(verified_name), country
FROM workspace_verifications WHERE level IN (2, 3) AND status = 'completed' AND btrim(verified_name) <> ''
ORDER BY workspace_id, btrim(verified_name), created_at DESC
ON CONFLICT DO NOTHING;
