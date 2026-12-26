package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresStore keeps drives and unfinished moves in PostgreSQL.
type PostgresStore struct{ pool *pgxpool.Pool }

func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore { return &PostgresStore{pool: pool} }

func (s *PostgresStore) Volumes(ctx context.Context) ([]Row, error) {
	rows, err := s.pool.Query(ctx, `
        SELECT name, COALESCE(volume_id::text, ''), state FROM storage_volumes ORDER BY name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Row, error) {
		var item Row
		return item, row.Scan(&item.Name, &item.ID, &item.State)
	})
}

func (s *PostgresStore) SaveVolume(ctx context.Context, row Row) error {
	_, err := s.pool.Exec(ctx, `
        INSERT INTO storage_volumes (name, volume_id, state) VALUES ($1, $2::uuid, $3)
        ON CONFLICT (name) DO UPDATE
        SET volume_id = EXCLUDED.volume_id, state = EXCLUDED.state, updated_at = now()`,
		row.Name, row.ID, row.State)
	return err
}

// SetVolumeState refuses to retire a drive that a live photo or an unfinished
// move still refers to.
func (s *PostgresStore) SetVolumeState(ctx context.Context, name string, state State) error {
	command, err := s.pool.Exec(ctx, `
        UPDATE storage_volumes SET state = $2, updated_at = now()
        WHERE name = $1 AND state <> 'removed'
          AND ($2 <> 'removed' OR (
              NOT EXISTS (SELECT 1 FROM assets WHERE volume = $1 AND deleted_at IS NULL)
              AND NOT EXISTS (SELECT 1 FROM storage_leftovers WHERE volume = $1)))`, name, state)
	if err != nil {
		return err
	}
	if command.RowsAffected() == 1 {
		return nil
	}
	if state == Removed {
		return ErrDriveInUse
	}
	return ErrUnknownDrive
}

func (s *PostgresStore) ObserveVolume(ctx context.Context, name string, total, free int64) error {
	_, err := s.pool.Exec(ctx, `
        UPDATE storage_volumes SET last_seen_at = now(), total_bytes = $2, free_bytes = $3 WHERE name = $1`,
		name, max(0, total), max(0, free))
	return err
}

func (s *PostgresStore) VolumeUsage(ctx context.Context) (map[string]Usage, error) {
	rows, err := s.pool.Query(ctx, `
        SELECT volume, count(*), COALESCE(sum(byte_size), 0)::bigint
        FROM assets WHERE deleted_at IS NULL GROUP BY volume`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	usage := map[string]Usage{}
	for rows.Next() {
		var name string
		var item Usage
		if err := rows.Scan(&name, &item.Files, &item.Bytes); err != nil {
			return nil, err
		}
		usage[name] = item
	}
	return usage, rows.Err()
}

// File is a live original as the mover needs it.
type File struct {
	AssetID string
	OwnerID string
	Key     string
	Size    int64
	Hash    [32]byte
	Volume  string
}

// Leftover is a copy that assets.volume does not point at.
type Leftover struct {
	AssetID string
	Volume  string
	Key     string
	Hash    [32]byte
	Size    int64
	// Live is the drive of the live photo with the same content, or "".
	Live string
}

// MoveStore records moves so a crash never loses track of a copy.
type MoveStore interface {
	// LargestFiles lists live files on a drive of at most maxBytes.
	LargestFiles(ctx context.Context, volume string, maxBytes int64, skip []string, limit int) ([]File, error)
	// LiveFile reloads a file; ok is false when it was deleted.
	LiveFile(ctx context.Context, assetID string) (file File, ok bool, err error)
	BeginMove(ctx context.Context, assetID, to string) error
	// FinishMove makes the new copy the photo and the old one a leftover.
	FinishMove(ctx context.Context, assetID, from, to string) error
	Leftovers(ctx context.Context) ([]Leftover, error)
	// Adopted points the live photo at a leftover copy after all.
	AdoptLeftover(ctx context.Context, leftover Leftover) error
	ForgetLeftover(ctx context.Context, assetID, volume string) error
}

const fileColumns = `id::text, owner_id::text, storage_key, byte_size, content_sha256, volume`

func scanFile(row pgx.CollectableRow) (File, error) {
	var file File
	var hash []byte
	if err := row.Scan(&file.AssetID, &file.OwnerID, &file.Key, &file.Size, &hash, &file.Volume); err != nil {
		return file, err
	}
	if len(hash) != len(file.Hash) {
		return file, fmt.Errorf("asset %s has invalid content hash length", file.AssetID)
	}
	copy(file.Hash[:], hash)
	return file, nil
}

func (s *PostgresStore) LargestFiles(ctx context.Context, volume string, maxBytes int64, skip []string, limit int) ([]File, error) {
	if skip == nil {
		skip = []string{}
	}
	rows, err := s.pool.Query(ctx, `
        SELECT `+fileColumns+` FROM assets
        WHERE volume = $1 AND deleted_at IS NULL AND byte_size <= $2 AND NOT id = ANY($3::uuid[])
        ORDER BY byte_size DESC LIMIT $4`, volume, maxBytes, skip, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanFile)
}

func (s *PostgresStore) LiveFile(ctx context.Context, assetID string) (File, bool, error) {
	rows, err := s.pool.Query(ctx, `
        SELECT `+fileColumns+` FROM assets WHERE id = $1::uuid AND deleted_at IS NULL`, assetID)
	if err != nil {
		return File{}, false, err
	}
	file, err := pgx.CollectExactlyOneRow(rows, scanFile)
	if errors.Is(err, pgx.ErrNoRows) {
		return File{}, false, nil
	}
	return file, err == nil, err
}

func (s *PostgresStore) BeginMove(ctx context.Context, assetID, to string) error {
	_, err := s.pool.Exec(ctx, `
        INSERT INTO storage_leftovers (asset_id, volume) VALUES ($1::uuid, $2)
        ON CONFLICT (asset_id, volume) DO NOTHING`, assetID, to)
	return err
}

func (s *PostgresStore) FinishMove(ctx context.Context, assetID, from, to string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := Repoint(ctx, tx, assetID, from, to); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Repoint moves a live photo from one drive to another inside tx and records
// the copy on the old drive as a leftover.
func Repoint(ctx context.Context, tx pgx.Tx, assetID, from, to string) error {
	command, err := tx.Exec(ctx, `
        UPDATE assets SET volume = $3 WHERE id = $1::uuid AND volume = $2 AND deleted_at IS NULL`, assetID, from, to)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return fmt.Errorf("photo %s changed while it was moved", assetID)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM storage_leftovers WHERE asset_id = $1::uuid AND volume = $2`, assetID, to); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
        INSERT INTO storage_leftovers (asset_id, volume) VALUES ($1::uuid, $2)
        ON CONFLICT (asset_id, volume) DO NOTHING`, assetID, from)
	return err
}

func (s *PostgresStore) Leftovers(ctx context.Context) ([]Leftover, error) {
	rows, err := s.pool.Query(ctx, `
        SELECT leftover.asset_id::text, leftover.volume, asset.storage_key, asset.content_sha256, asset.byte_size,
               COALESCE((SELECT live.volume FROM assets live
                         WHERE live.owner_id = asset.owner_id AND live.storage_key = asset.storage_key
                           AND live.deleted_at IS NULL), '')
        FROM storage_leftovers leftover JOIN assets asset ON asset.id = leftover.asset_id
        ORDER BY leftover.created_at`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Leftover, error) {
		var item Leftover
		var hash []byte
		if err := row.Scan(&item.AssetID, &item.Volume, &item.Key, &hash, &item.Size, &item.Live); err != nil {
			return item, err
		}
		if len(hash) != len(item.Hash) {
			return item, fmt.Errorf("asset %s has invalid content hash length", item.AssetID)
		}
		copy(item.Hash[:], hash)
		return item, nil
	})
}

func (s *PostgresStore) AdoptLeftover(ctx context.Context, leftover Leftover) error {
	return s.FinishMove(ctx, leftover.AssetID, leftover.Live, leftover.Volume)
}

func (s *PostgresStore) ForgetLeftover(ctx context.Context, assetID, volume string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM storage_leftovers WHERE asset_id = $1::uuid AND volume = $2`, assetID, volume)
	return err
}
