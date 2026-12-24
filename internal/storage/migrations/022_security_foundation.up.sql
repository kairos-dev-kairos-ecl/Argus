-- 022_security_foundation.up.sql
-- Tables and columns for MFA, app-bound API keys and server settings.
--
-- DELETES every API key and every session, which cannot be undone. Keys must be
-- recreated and users must log in again. Nothing else is deleted.

DELETE FROM api_keys;
DELETE FROM sessions;

-- A key belongs to an existing app, and goes with it
ALTER TABLE api_keys
    ADD CONSTRAINT api_keys_app_id_fkey
    FOREIGN KEY (app_id) REFERENCES apps(app_id) ON DELETE CASCADE;

CREATE TABLE user_backup_codes (
    user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    code_hash  TEXT NOT NULL,
    used_at    TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_id, code_hash)
);

-- A secret waiting for its first code
CREATE TABLE mfa_enrollments (
    user_id          UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    secret_encrypted TEXT NOT NULL,
    expires_at       TIMESTAMPTZ NOT NULL
);

ALTER TABLE users
    ADD COLUMN mfa_last_step    BIGINT,  -- last TOTP step accepted
    ADD COLUMN mfa_failed_count INT NOT NULL DEFAULT 0,
    ADD COLUMN mfa_locked_until TIMESTAMPTZ;

CREATE TABLE instance_settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
