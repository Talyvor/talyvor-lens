-- B41.201 — the owner's answers to the scam check before a first payment (B41.13), kept with the payment:
-- {"told_to_pay_urgently": bool, "details_by_message": bool, "confirmed_anyway": bool}. NULL when no check was asked.
ALTER TABLE money_payments ADD COLUMN IF NOT EXISTS scam_check JSONB;
