BEGIN;

ALTER TABLE users ADD COLUMN admin_reset_at timestamptz;

COMMIT;
