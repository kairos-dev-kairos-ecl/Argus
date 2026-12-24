-- 022_security_foundation.down.sql
-- Restores the schema of 021, not the data:
--   * the API keys and sessions that 022 deleted do not come back;
--   * backup codes, pending enrolments, MFA counters and instance settings
--     written since are lost.

DROP TABLE IF EXISTS instance_settings;

ALTER TABLE users
    DROP COLUMN IF EXISTS mfa_last_step,
    DROP COLUMN IF EXISTS mfa_failed_count,
    DROP COLUMN IF EXISTS mfa_locked_until;

DROP TABLE IF EXISTS mfa_enrollments;
DROP TABLE IF EXISTS user_backup_codes;

ALTER TABLE api_keys DROP CONSTRAINT IF EXISTS api_keys_app_id_fkey;
