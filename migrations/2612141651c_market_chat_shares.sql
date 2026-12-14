-- B68.62: a Marketplace listing shared in a chat (market/chat_shares.go).
--
-- market_chat_shares: each reference Lens gave out to share a listing in a chat. A chat's messages are sealed, so the
-- message carries only the reference; the apps draw the card from the listing it names here, never from the message's
-- words. A reference Lens never gave out names nothing.
--   ref:          the reference, "mls_" and 32 hex characters, unguessable.
--   listing_id:   the listing it names.
--   workspace_id: the workspace that shared it, for its deletion.
--   shared_by:    who in it shared it: user:<id>, agent:<id>, or the key or session it came with.
CREATE TABLE IF NOT EXISTS market_chat_shares (
    ref          TEXT PRIMARY KEY CHECK (ref ~ '^mls_[0-9a-f]{32}$'),
    listing_id   TEXT NOT NULL REFERENCES market_listings (id) ON DELETE CASCADE,
    workspace_id TEXT NOT NULL,
    shared_by    TEXT NOT NULL CHECK (shared_by <> ''),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_market_chat_shares_workspace ON market_chat_shares (workspace_id);
