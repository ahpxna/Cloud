BEGIN;

LOCK TABLE assets IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM assets) THEN
        RAISE EXCEPTION 'Empty the library before enabling media encryption at rest';
    END IF;
END $$;

ALTER TABLE assets
    ADD COLUMN stored_sha256 bytea NOT NULL CHECK (octet_length(stored_sha256) = 32),
    ADD COLUMN stored_size bigint NOT NULL CHECK (stored_size > 0);

DROP INDEX assets_by_volume;
CREATE INDEX assets_by_volume ON assets (volume, stored_size DESC) WHERE deleted_at IS NULL;

CREATE TABLE media_key_id (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    key_id text NOT NULL CHECK (key_id ~ '^[0-9a-f]{16}$')
);

COMMIT;
