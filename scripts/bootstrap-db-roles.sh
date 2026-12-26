#!/bin/sh
set -eu

mode="${1:-}"
: "${POSTGRES_DB:?POSTGRES_DB is required}"
: "${POSTGRES_USER:?POSTGRES_USER is required}"
: "${POSTGRES_PASSWORD:?POSTGRES_PASSWORD is required}"

psql_super() {
  PGPASSWORD="$POSTGRES_PASSWORD" psql \
    --host="${PGHOST:-postgres}" \
    --port="${PGPORT:-5432}" \
    --username="$POSTGRES_USER" \
    --dbname="$POSTGRES_DB" \
    --set=ON_ERROR_STOP=1 \
    "$@"
}

case "$mode" in
  bootstrap)
    : "${GATEWAY_DB_PASSWORD:?GATEWAY_DB_PASSWORD is required}"
    : "${ADMIN_DB_PASSWORD:?ADMIN_DB_PASSWORD is required}"
    : "${INTEGRITY_DB_PASSWORD:?INTEGRITY_DB_PASSWORD is required}"
    : "${READONLY_DB_PASSWORD:?READONLY_DB_PASSWORD is required}"
    : "${BACKUP_DB_PASSWORD:?BACKUP_DB_PASSWORD is required}"
    : "${SESSION_MAINTENANCE_DB_PASSWORD:?SESSION_MAINTENANCE_DB_PASSWORD is required}"
    psql_super \
      --set=gateway_password="$GATEWAY_DB_PASSWORD" \
      --set=admin_password="$ADMIN_DB_PASSWORD" \
      --set=integrity_password="$INTEGRITY_DB_PASSWORD" \
      --set=readonly_password="$READONLY_DB_PASSWORD" \
      --set=backup_password="$BACKUP_DB_PASSWORD" \
      --set=session_maintenance_password="$SESSION_MAINTENANCE_DB_PASSWORD" <<'SQL'
SELECT format(
  'CREATE ROLE photo_cloud_gateway LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD %L',
  :'gateway_password'
)
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'photo_cloud_gateway') \gexec
SELECT format(
  'CREATE ROLE photo_cloud_admin LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD %L',
  :'admin_password'
)
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'photo_cloud_admin') \gexec
SELECT format(
  'CREATE ROLE photo_cloud_integrity LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD %L',
  :'integrity_password'
)
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'photo_cloud_integrity') \gexec
SELECT format(
  'CREATE ROLE photo_cloud_readonly LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD %L',
  :'readonly_password'
)
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'photo_cloud_readonly') \gexec
SELECT format(
  'CREATE ROLE photo_cloud_backup LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD %L',
  :'backup_password'
)
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'photo_cloud_backup') \gexec
SELECT format(
  'CREATE ROLE photo_cloud_session_maintenance LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD %L',
  :'session_maintenance_password'
)
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'photo_cloud_session_maintenance') \gexec

-- Rotate passwords on every bootstrap so changing .env does not require a
-- manual ALTER ROLE on an existing installation.
SELECT format('ALTER ROLE photo_cloud_gateway PASSWORD %L', :'gateway_password') \gexec
SELECT format('ALTER ROLE photo_cloud_admin PASSWORD %L', :'admin_password') \gexec
SELECT format('ALTER ROLE photo_cloud_integrity PASSWORD %L', :'integrity_password') \gexec
SELECT format('ALTER ROLE photo_cloud_readonly PASSWORD %L', :'readonly_password') \gexec
SELECT format('ALTER ROLE photo_cloud_backup PASSWORD %L', :'backup_password') \gexec
SELECT format('ALTER ROLE photo_cloud_session_maintenance PASSWORD %L', :'session_maintenance_password') \gexec
SQL
    ;;
  finalize)
    psql_super <<'SQL'
-- Start from no ambient privileges. Runtime roles receive only the tables each
-- process actually touches; a compromised Internet-facing gateway therefore
-- cannot rewrite manifest/scrub evidence or schema migration history.
SELECT format(
  'REVOKE ALL PRIVILEGES ON DATABASE %I FROM photo_cloud_gateway, photo_cloud_admin, photo_cloud_integrity, photo_cloud_readonly, photo_cloud_backup, photo_cloud_session_maintenance',
  current_database()
) \gexec
SELECT format(
  'GRANT CONNECT ON DATABASE %I TO photo_cloud_gateway, photo_cloud_admin, photo_cloud_integrity, photo_cloud_readonly, photo_cloud_backup, photo_cloud_session_maintenance',
  current_database()
) \gexec
REVOKE ALL ON SCHEMA public FROM photo_cloud_gateway, photo_cloud_admin, photo_cloud_integrity, photo_cloud_readonly, photo_cloud_backup, photo_cloud_session_maintenance;
-- Existing databases upgraded from older PostgreSQL releases can retain the
-- historical PUBLIC CREATE grant. Remove it explicitly before granting the
-- scoped runtime roles any schema access.
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
GRANT USAGE ON SCHEMA public TO photo_cloud_gateway, photo_cloud_admin, photo_cloud_integrity, photo_cloud_readonly, photo_cloud_backup, photo_cloud_session_maintenance;

REVOKE ALL ON ALL TABLES IN SCHEMA public FROM photo_cloud_gateway, photo_cloud_admin, photo_cloud_integrity, photo_cloud_readonly, photo_cloud_backup, photo_cloud_session_maintenance;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM photo_cloud_gateway, photo_cloud_admin, photo_cloud_integrity, photo_cloud_readonly, photo_cloud_backup, photo_cloud_session_maintenance;

-- Gateway: auth/session/MFA state machine + upload state machine + visible asset
-- reads. upload_events remains append-only at the privilege layer as well as by
-- trigger: the gateway can insert events but cannot update or delete them.
GRANT SELECT ON users TO photo_cloud_gateway;
GRANT UPDATE (auth_epoch, display_name, library_lock_enabled, password_hash) ON users TO photo_cloud_gateway;
GRANT SELECT, INSERT ON device_sessions TO photo_cloud_gateway;
GRANT UPDATE (last_used_at, expires_at, revoked_at, library_unlocked_until, library_lock_version) ON device_sessions TO photo_cloud_gateway;
GRANT SELECT, INSERT, UPDATE ON user_sessions TO photo_cloud_gateway;
GRANT SELECT, INSERT, UPDATE, DELETE ON login_throttles TO photo_cloud_gateway;
GRANT SELECT, INSERT, UPDATE, DELETE ON user_mfa_totp TO photo_cloud_gateway;
GRANT SELECT, INSERT, UPDATE, DELETE ON user_mfa_recovery_codes TO photo_cloud_gateway;
GRANT SELECT, INSERT, UPDATE, DELETE ON mfa_challenges TO photo_cloud_gateway;
GRANT SELECT, INSERT, UPDATE, DELETE ON mfa_action_throttles TO photo_cloud_gateway;
GRANT SELECT, INSERT, UPDATE ON upload_sessions TO photo_cloud_gateway;
GRANT SELECT, INSERT, UPDATE ON upload_session_throttles TO photo_cloud_gateway;
GRANT SELECT, INSERT ON assets TO photo_cloud_gateway;
GRANT SELECT, INSERT ON media_key_id TO photo_cloud_gateway;
-- Library curation and extracted capture metadata. Identity, content hash,
-- storage key and size stay immutable for the gateway; a purge only
-- tombstones the row (deleted_at) and assets can never be deleted.
GRANT UPDATE (
  favorite, hidden, caption, trashed_at, deleted_at,
  captured_at, width, height, duration_ms, metadata, live_photo_id, subtype,
  latitude, longitude, metadata_version, volume
) ON assets TO photo_cloud_gateway;
GRANT SELECT, INSERT ON upload_events, asset_events TO photo_cloud_gateway;
GRANT SELECT, INSERT, UPDATE ON device_upload_keys TO photo_cloud_gateway;
-- Photo drives, live settings and the admin panel's append-only history.
GRANT SELECT, INSERT, UPDATE ON storage_volumes TO photo_cloud_gateway;
GRANT SELECT, INSERT, DELETE ON storage_leftovers TO photo_cloud_gateway;
GRANT SELECT, UPDATE ON server_settings TO photo_cloud_gateway;
GRANT SELECT, INSERT ON admin_events TO photo_cloud_gateway;
GRANT SELECT (version) ON schema_migrations TO photo_cloud_gateway;
GRANT SELECT, INSERT, UPDATE, DELETE ON album_folders, albums, album_members, album_assets, album_likes, album_comments, place_labels TO photo_cloud_gateway;

-- uuidv7() does not require sequence rights, but the append-only event tables
-- use identity sequences. Grant only those generated sequences to the gateway.
GRANT USAGE, SELECT ON SEQUENCE upload_events_sequence_id_seq, asset_events_sequence_id_seq TO photo_cloud_gateway;

-- Admin one-shot tooling provisions accounts and runs the account lifecycle
-- (disable, password/MFA reset, device revocation, deletion). It can overwrite
-- but never read password hashes, can revoke but never mint sessions, and
-- cannot mutate upload/integrity/audit history.
GRANT INSERT ON users TO photo_cloud_admin;
GRANT SELECT (id, email, display_name, role, state, quota_bytes, auth_epoch, created_at, deleted_at) ON users TO photo_cloud_admin;
GRANT UPDATE (password_hash, role, state, quota_bytes, auth_epoch, updated_at, deleted_at, admin_reset_at) ON users TO photo_cloud_admin;
GRANT SELECT (id, user_id, revoked_at, expires_at) ON device_sessions TO photo_cloud_admin;
GRANT UPDATE (revoked_at, last_used_at) ON device_sessions TO photo_cloud_admin;
GRANT SELECT (device_session_id, revoked_at) ON user_sessions TO photo_cloud_admin;
GRANT UPDATE (revoked_at, last_used_at) ON user_sessions TO photo_cloud_admin;
GRANT SELECT (user_id, confirmed_at) ON user_mfa_totp TO photo_cloud_admin;
GRANT DELETE ON user_mfa_totp TO photo_cloud_admin;
GRANT SELECT (user_id) ON user_mfa_recovery_codes, mfa_action_throttles TO photo_cloud_admin;
GRANT DELETE ON user_mfa_recovery_codes, mfa_action_throttles TO photo_cloud_admin;
GRANT SELECT (user_id, revoked_at) ON device_upload_keys TO photo_cloud_admin;
GRANT UPDATE (revoked_at) ON device_upload_keys TO photo_cloud_admin;

-- Integrity jobs can read the durable inventory and append their own evidence.
-- They cannot mutate uploads, users, assets, or upload_events.
GRANT SELECT ON assets, upload_sessions, signed_manifests, asset_integrity_checks TO photo_cloud_integrity;
GRANT INSERT ON signed_manifests, asset_integrity_checks TO photo_cloud_integrity;
GRANT USAGE, SELECT ON SEQUENCE asset_integrity_checks_id_seq TO photo_cloud_integrity;

-- Metrics/export processes are deliberately read-only and see only the
-- operational/integrity tables they query; auth secrets and session rows are
-- not exposed to observability credentials.
GRANT SELECT ON upload_sessions, assets, upload_events, asset_integrity_checks, signed_manifests, asset_events, storage_volumes TO photo_cloud_readonly;

-- Session history retention is a one-shot maintenance identity, not a gateway privilege.
GRANT SELECT, DELETE ON user_sessions, device_sessions TO photo_cloud_session_maintenance;

-- The backup worker can dump all application data and write its own state.
GRANT SELECT ON backup_schedule, backup_worker_status, backup_destinations, backup_locations,
  backup_repositories, backup_jobs TO photo_cloud_gateway;
GRANT INSERT (kind, destination, requested_by) ON backup_jobs TO photo_cloud_gateway;
GRANT UPDATE (enabled, hour, minute, keep_daily, keep_weekly, keep_monthly, upload_limit_kbps)
  ON backup_schedule TO photo_cloud_gateway;
GRANT UPDATE (enabled, location) ON backup_destinations TO photo_cloud_gateway;
GRANT UPDATE (cancel_requested_at) ON backup_jobs TO photo_cloud_gateway;
GRANT INSERT, UPDATE, DELETE ON backup_worker_status, backup_destinations, backup_locations,
  backup_repositories, backup_jobs TO photo_cloud_backup;
GRANT SELECT ON ALL TABLES IN SCHEMA public TO photo_cloud_backup;
GRANT SELECT ON ALL SEQUENCES IN SCHEMA public TO photo_cloud_backup;

-- Do not silently widen privileges on future migrations. New tables are denied
-- until this script is updated explicitly; this makes schema growth fail closed.
SELECT format(
  'ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA public REVOKE ALL ON TABLES FROM photo_cloud_gateway, photo_cloud_admin, photo_cloud_integrity, photo_cloud_readonly, photo_cloud_backup, photo_cloud_session_maintenance',
  current_user
) \gexec
SELECT format(
  'ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA public REVOKE ALL ON SEQUENCES FROM photo_cloud_gateway, photo_cloud_admin, photo_cloud_integrity, photo_cloud_readonly, photo_cloud_backup, photo_cloud_session_maintenance',
  current_user
) \gexec

-- Fail startup if a future edit accidentally widens a sensitive runtime role.
DO $$
BEGIN
  IF EXISTS (
    SELECT 1 FROM pg_roles
    WHERE rolname IN ('photo_cloud_gateway', 'photo_cloud_admin', 'photo_cloud_integrity', 'photo_cloud_readonly', 'photo_cloud_backup')
      AND (rolsuper OR rolcreatedb OR rolcreaterole OR rolreplication OR rolbypassrls)
  ) THEN
    RAISE EXCEPTION 'runtime database role unexpectedly has elevated role attributes';
  END IF;
  IF has_table_privilege('photo_cloud_gateway', 'signed_manifests', 'INSERT')
     OR has_table_privilege('photo_cloud_gateway', 'asset_integrity_checks', 'INSERT')
     OR has_table_privilege('photo_cloud_gateway', 'schema_migrations', 'UPDATE') THEN
    RAISE EXCEPTION 'gateway database role can mutate integrity/migration evidence';
  END IF;
  IF NOT has_column_privilege('photo_cloud_gateway', 'users', 'library_lock_enabled', 'UPDATE')
     OR NOT has_column_privilege('photo_cloud_gateway', 'device_sessions', 'library_unlocked_until', 'UPDATE')
     OR NOT has_column_privilege('photo_cloud_gateway', 'device_sessions', 'library_lock_version', 'UPDATE')
     OR has_column_privilege('photo_cloud_admin', 'users', 'library_lock_enabled', 'UPDATE')
     OR has_column_privilege('photo_cloud_admin', 'device_sessions', 'library_unlocked_until', 'UPDATE') THEN
    RAISE EXCEPTION 'library lock column privileges are incorrect';
  END IF;
  IF has_column_privilege('photo_cloud_admin', 'device_sessions', 'library_lock_version', 'UPDATE') THEN
    RAISE EXCEPTION 'library lock column privileges are incorrect';
  END IF;
  IF NOT has_column_privilege('photo_cloud_gateway', 'users', 'password_hash', 'UPDATE') THEN
    RAISE EXCEPTION 'gateway cannot change user passwords';
  END IF;
  IF has_table_privilege('photo_cloud_gateway', 'assets', 'DELETE')
     OR has_column_privilege('photo_cloud_gateway', 'assets', 'content_sha256', 'UPDATE')
     OR has_column_privilege('photo_cloud_gateway', 'assets', 'storage_key', 'UPDATE')
     OR has_column_privilege('photo_cloud_gateway', 'assets', 'owner_id', 'UPDATE')
     OR has_column_privilege('photo_cloud_gateway', 'assets', 'byte_size', 'UPDATE')
     OR has_column_privilege('photo_cloud_gateway', 'assets', 'stored_sha256', 'UPDATE')
     OR has_column_privilege('photo_cloud_gateway', 'assets', 'stored_size', 'UPDATE')
     OR has_table_privilege('photo_cloud_gateway', 'asset_events', 'UPDATE')
     OR has_table_privilege('photo_cloud_gateway', 'asset_events', 'DELETE')
     OR has_table_privilege('photo_cloud_gateway', 'upload_events', 'UPDATE')
     OR has_table_privilege('photo_cloud_gateway', 'upload_events', 'DELETE') THEN
    RAISE EXCEPTION 'gateway database role can rewrite asset identity or audit history';
  END IF;
  IF has_table_privilege('photo_cloud_readonly', 'users', 'SELECT')
     OR has_table_privilege('photo_cloud_readonly', 'user_sessions', 'SELECT')
     OR has_table_privilege('photo_cloud_readonly', 'device_sessions', 'SELECT')
     OR has_table_privilege('photo_cloud_readonly', 'device_upload_keys', 'SELECT') THEN
    RAISE EXCEPTION 'observability database role can read auth/session tables';
  END IF;
  IF has_column_privilege('photo_cloud_admin', 'users', 'password_hash', 'SELECT')
     OR has_column_privilege('photo_cloud_admin', 'user_mfa_totp', 'encrypted_secret', 'SELECT')
     OR has_column_privilege('photo_cloud_admin', 'user_sessions', 'refresh_token_sha256', 'SELECT')
     OR has_column_privilege('photo_cloud_admin', 'device_upload_keys', 'key_sha256', 'SELECT')
     OR has_table_privilege('photo_cloud_admin', 'device_upload_keys', 'INSERT')
     OR has_table_privilege('photo_cloud_admin', 'device_sessions', 'INSERT')
     OR has_table_privilege('photo_cloud_admin', 'user_sessions', 'INSERT')
     OR has_table_privilege('photo_cloud_admin', 'upload_events', 'INSERT') THEN
    RAISE EXCEPTION 'admin database role can read secrets or mint sessions';
  END IF;
  IF has_table_privilege('photo_cloud_backup', 'users', 'UPDATE') THEN
    RAISE EXCEPTION 'backup database role can modify users';
  END IF;
  IF has_table_privilege('photo_cloud_session_maintenance', 'user_sessions', 'UPDATE')
     OR has_table_privilege('photo_cloud_session_maintenance', 'users', 'SELECT') THEN
    RAISE EXCEPTION 'session maintenance role is over-privileged';
  END IF;
  IF has_schema_privilege('photo_cloud_gateway', 'public', 'CREATE')
     OR has_schema_privilege('photo_cloud_admin', 'public', 'CREATE')
     OR has_schema_privilege('photo_cloud_integrity', 'public', 'CREATE')
     OR has_schema_privilege('photo_cloud_readonly', 'public', 'CREATE')
     OR has_schema_privilege('photo_cloud_backup', 'public', 'CREATE') THEN
    RAISE EXCEPTION 'runtime database role can create objects in public schema';
  END IF;
END
$$;
SQL
    ;;
  *)
    echo "usage: $0 bootstrap|finalize" >&2
    exit 64
    ;;
esac
