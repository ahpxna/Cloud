BEGIN;

-- Drives that hold originals. "main" is the media root, which also keeps
-- uploads in progress and previews; every other row is a folder below the
-- volumes root whose marker file carries the same volume_id.
CREATE TABLE storage_volumes (
    name text PRIMARY KEY CHECK (name ~ '^[a-z0-9][a-z0-9-]{0,30}$'),
    volume_id uuid UNIQUE,
    state text NOT NULL DEFAULT 'active'
        CHECK (state IN ('active', 'read_only', 'draining', 'removed')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz,
    total_bytes bigint CHECK (total_bytes >= 0),
    free_bytes bigint CHECK (free_bytes >= 0),
    CHECK ((name = 'main') = (volume_id IS NULL)),
    CHECK (name <> 'main' OR state <> 'removed')
);
INSERT INTO storage_volumes (name) VALUES ('main');

ALTER TABLE assets
    ADD COLUMN volume text NOT NULL DEFAULT 'main' REFERENCES storage_volumes(name);
CREATE INDEX assets_by_volume ON assets (volume, byte_size DESC) WHERE deleted_at IS NULL;

-- A copy of an asset that is not the one assets.volume points at: a move that
-- has not finished, or the old copy after one. A crash leaves the row, so the
-- copy is always found and deleted.
CREATE TABLE storage_leftovers (
    asset_id uuid NOT NULL REFERENCES assets(id),
    volume text NOT NULL REFERENCES storage_volumes(name),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (asset_id, volume)
);

-- Settings the owner changes in the admin panel. A missing key means the
-- server's configured default.
CREATE TABLE server_settings (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    settings jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(settings) = 'object'),
    updated_at timestamptz NOT NULL DEFAULT now(),
    updated_by uuid REFERENCES users(id)
);
INSERT INTO server_settings DEFAULT VALUES;

-- Who changed what in the admin panel. Append-only.
CREATE TABLE admin_events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    occurred_at timestamptz NOT NULL DEFAULT now(),
    actor_id uuid NOT NULL REFERENCES users(id),
    action text NOT NULL,
    detail jsonb NOT NULL DEFAULT '{}'::jsonb
);
CREATE INDEX admin_events_newest ON admin_events (id DESC);

CREATE FUNCTION reject_admin_event_mutation() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'admin_events is append-only';
END
$$;
CREATE TRIGGER admin_events_no_update
    BEFORE UPDATE OR DELETE ON admin_events
    FOR EACH ROW EXECUTE FUNCTION reject_admin_event_mutation();

COMMIT;
