BEGIN;

CREATE TABLE backup_schedule (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    enabled boolean NOT NULL DEFAULT true,
    hour integer NOT NULL DEFAULT 3 CHECK (hour BETWEEN 0 AND 23),
    minute integer NOT NULL DEFAULT 30 CHECK (minute BETWEEN 0 AND 59),
    keep_daily integer NOT NULL DEFAULT 7 CHECK (keep_daily BETWEEN 1 AND 3650),
    keep_weekly integer NOT NULL DEFAULT 5 CHECK (keep_weekly BETWEEN 1 AND 520),
    keep_monthly integer NOT NULL DEFAULT 12 CHECK (keep_monthly BETWEEN 1 AND 120),
    upload_limit_kbps integer NOT NULL DEFAULT 0 CHECK (upload_limit_kbps BETWEEN 0 AND 10000000)
);

INSERT INTO backup_schedule DEFAULT VALUES;

CREATE TABLE backup_worker_status (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    seen_at timestamptz
);

INSERT INTO backup_worker_status DEFAULT VALUES;

CREATE TABLE backup_destinations (
    name text PRIMARY KEY CHECK (name IN ('folder', 'gdrive')),
    enabled boolean NOT NULL DEFAULT false,
    location text NOT NULL DEFAULT '' CHECK (location = '' OR (name = 'folder' AND location ~ '^[a-z0-9][a-z0-9-]{0,30}$')),
    ready boolean NOT NULL DEFAULT false,
    problem text NOT NULL DEFAULT '',
    free_bytes bigint,
    used_bytes bigint,
    next_run_at timestamptz,
    last_scheduled_on date
);

INSERT INTO backup_destinations (name) VALUES ('folder'), ('gdrive');

CREATE TABLE backup_repositories (
    destination text NOT NULL REFERENCES backup_destinations(name),
    location text NOT NULL,
    repository_id text CHECK (repository_id ~ '^[0-9a-f]{64}$'),
    last_success_at timestamptz,
    last_verified_at timestamptz,
    snapshots integer NOT NULL DEFAULT 0,
    PRIMARY KEY (destination, location)
);

CREATE TABLE backup_locations (
    name text PRIMARY KEY CHECK (name = '' OR name ~ '^[a-z0-9][a-z0-9-]{0,30}$'),
    known boolean NOT NULL,
    free_bytes bigint NOT NULL,
    total_bytes bigint NOT NULL,
    problem text NOT NULL
);

CREATE TABLE backup_jobs (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    kind text NOT NULL CHECK (kind IN ('backup', 'verify')),
    destination text NOT NULL REFERENCES backup_destinations(name),
    requested_by uuid REFERENCES users(id),
    state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'running', 'succeeded', 'failed', 'cancelled')),
    created_at timestamptz NOT NULL DEFAULT now(),
    started_at timestamptz,
    finished_at timestamptz,
    cancel_requested_at timestamptz,
    step text NOT NULL DEFAULT '',
    done_bytes bigint NOT NULL DEFAULT 0,
    total_bytes bigint NOT NULL DEFAULT 0,
    added_bytes bigint NOT NULL DEFAULT 0,
    done_files bigint NOT NULL DEFAULT 0,
    total_files bigint NOT NULL DEFAULT 0,
    error_code text NOT NULL DEFAULT '',
    error_detail text NOT NULL DEFAULT ''
);

CREATE UNIQUE INDEX backup_jobs_one_pending
    ON backup_jobs (destination, kind) WHERE state IN ('queued', 'running');
CREATE INDEX backup_jobs_recent ON backup_jobs (created_at DESC, id DESC);

COMMIT;
