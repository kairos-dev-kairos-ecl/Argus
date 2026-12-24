-- 024_users_email_lower.up.sql
-- One account for each email address, whatever its letter case. Which of two
-- accounts to keep is not for a migration to say, so it stops if there are any.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM users GROUP BY lower(email) HAVING count(*) > 1) THEN
        RAISE EXCEPTION USING MESSAGE =
            'migration 024: some users have email addresses that differ only by letter case. '
            'Nothing was changed. Find them with: '
            'SELECT id, email, role, status FROM users WHERE lower(email) IN '
            '(SELECT lower(email) FROM users GROUP BY 1 HAVING count(*) > 1); '
            'change all but one address of each, then run: '
            'UPDATE schema_migrations SET version = 23, dirty = false; and start again';
    END IF;
END $$;

CREATE UNIQUE INDEX users_email_lower_key ON users (lower(email));
