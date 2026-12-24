-- 023_session_used_tokens.down.sql
-- Sessions stay. The use of an old refresh token is no longer noticed.
DROP TABLE IF EXISTS session_used_tokens;
