-- B30.153 — who a designated person is, for ranking or clearing a close sanctions match (internal/screening/person.go).
--
-- born is each date of birth the list gives the designation (1961, 1961-03, 1961-03-12, 1960..1962, or as the list
-- prints one it does not read as a date); countries each nationality, citizenship, country of birth and address
-- country it gives, as printed; "; " between them, '' when the list gives none. Every name of one designation carries
-- the same. Rows loaded before this migration hold '' until their list is next downloaded, the daily refresh.

ALTER TABLE screening_entries ADD COLUMN IF NOT EXISTS born TEXT NOT NULL DEFAULT '';
ALTER TABLE screening_entries ADD COLUMN IF NOT EXISTS countries TEXT NOT NULL DEFAULT '';
