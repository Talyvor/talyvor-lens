-- B28.472 — wallet webhooks' signing secrets sealed at rest, and the sweep reading only what is new.
--
-- secret_sealed / previous_sealed: the endpoint's signing secret and, for a day after a rotation, the one before it,
-- each an envelope.Sealed as JSON under LENS_PROVIDER_SECRET_KEK (aad: the workspace and endpoint) — a key id, a
-- wrapped data key, nonces and ciphertext, and no plaintext. secret and previous_secret are left '' for new rows; a
-- row added before this keeps its plaintext only until the next send seals it and clears them.
--
-- The sweep queues each endpoint's events of a type from the newest it has queued (idx_wallet_webhook_events_mark),
-- and reads the source rows by workspace and time, so a sweep with nothing new reads no old row.
ALTER TABLE wallet_webhooks ADD COLUMN IF NOT EXISTS secret_sealed JSONB;
ALTER TABLE wallet_webhooks ADD COLUMN IF NOT EXISTS previous_sealed JSONB;
ALTER TABLE wallet_webhooks ALTER COLUMN secret SET DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_wallet_webhook_events_mark ON wallet_webhook_events (webhook_id, event_type, occurred_at DESC);
CREATE INDEX IF NOT EXISTS idx_agent_transfers_from_workspace ON agent_transfers (from_workspace_id, created_at);
CREATE INDEX IF NOT EXISTS idx_agent_transfers_to_workspace ON agent_transfers (to_workspace_id, created_at);
CREATE INDEX IF NOT EXISTS idx_agent_approvals_workspace_created ON agent_approvals (workspace_id, created_at);
CREATE INDEX IF NOT EXISTS idx_agent_approvals_workspace_decided ON agent_approvals (workspace_id, decided_at) WHERE decided_at IS NOT NULL;
