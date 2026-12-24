-- 023_session_used_tokens.up.sql
-- Refresh tokens that were exchanged for a new one. Using one again shortly
-- after is normal: two browser tabs share a cookie. Later it means that the
-- cookie was copied, and ends the session.
--
-- A new token is an HMAC of the nonce, keyed with the old token. So the server
-- can repeat its answer to whoever has the old token, and nobody can work out a
-- token from this table.
CREATE TABLE session_used_tokens (
    token_hash TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    next_nonce BYTEA NOT NULL,
    used_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_session_used_tokens_session_id ON session_used_tokens(session_id);
