-- B68.3 — the agent answers in its own thread. When its rules or limits refuse the reply turn an owner's message
-- started, the message is kept and carries the plain line saying so; no reply is written.
ALTER TABLE agent_thread_messages ADD COLUMN IF NOT EXISTS reply_stopped TEXT;
