package backup

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrInvalid       = errors.New("invalid backup settings")
	ErrNotFound      = errors.New("active backup job not found")
	ErrAlreadyQueued = errors.New("backup job already queued or running")
	locationName     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}$`)
)

type Schedule struct {
	Enabled         bool `json:"enabled"`
	Hour            int  `json:"hour"`
	Minute          int  `json:"minute"`
	KeepDaily       int  `json:"keep_daily"`
	KeepWeekly      int  `json:"keep_weekly"`
	KeepMonthly     int  `json:"keep_monthly"`
	UploadLimitKBps int  `json:"upload_limit_kbps"`
}

type Location struct {
	Name       string `json:"name"`
	Known      bool   `json:"known"`
	FreeBytes  int64  `json:"free_bytes"`
	TotalBytes int64  `json:"total_bytes"`
	Problem    string `json:"problem"`
}

type Destination struct {
	Name           string     `json:"name"`
	Enabled        bool       `json:"enabled"`
	Ready          bool       `json:"ready"`
	Problem        string     `json:"problem"`
	Location       string     `json:"location"`
	FreeBytes      *int64     `json:"free_bytes"`
	UsedBytes      *int64     `json:"used_bytes"`
	Snapshots      int        `json:"snapshots"`
	LastSuccessAt  *time.Time `json:"last_success_at"`
	LastVerifiedAt *time.Time `json:"last_verified_at"`
	NextRunAt      *time.Time `json:"next_run_at"`
}

type Job struct {
	ID          string     `json:"id"`
	Kind        string     `json:"kind"`
	Destination string     `json:"destination"`
	State       string     `json:"state"`
	CreatedAt   time.Time  `json:"created_at"`
	StartedAt   *time.Time `json:"started_at"`
	FinishedAt  *time.Time `json:"finished_at"`
	Step        string     `json:"step"`
	DoneBytes   int64      `json:"done_bytes"`
	TotalBytes  int64      `json:"total_bytes"`
	AddedBytes  int64      `json:"added_bytes"`
	DoneFiles   int64      `json:"done_files"`
	TotalFiles  int64      `json:"total_files"`
	ErrorCode   string     `json:"error_code"`
	ErrorDetail string     `json:"error_detail"`
}

type Overview struct {
	WorkerSeenAt *time.Time    `json:"worker_seen_at"`
	Schedule     Schedule      `json:"schedule"`
	Destinations []Destination `json:"destinations"`
	Locations    []Location    `json:"locations"`
	Jobs         []Job         `json:"jobs"`
}

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const scheduleColumns = `enabled, hour, minute, keep_daily, keep_weekly, keep_monthly, upload_limit_kbps`
const jobColumns = `id::text, kind, destination, state, created_at, started_at, finished_at, step, done_bytes, total_bytes, added_bytes, done_files, total_files, error_code, error_detail`

func (s *Store) schedule(ctx context.Context) (Schedule, error) {
	var schedule Schedule
	err := s.pool.QueryRow(ctx, `SELECT `+scheduleColumns+` FROM backup_schedule`).Scan(
		&schedule.Enabled, &schedule.Hour, &schedule.Minute, &schedule.KeepDaily, &schedule.KeepWeekly,
		&schedule.KeepMonthly, &schedule.UploadLimitKBps)
	return schedule, err
}

func (s *Store) Overview(ctx context.Context) (Overview, error) {
	var result Overview
	var err error
	if result.Schedule, err = s.schedule(ctx); err != nil {
		return result, err
	}
	if err := s.pool.QueryRow(ctx, `SELECT seen_at FROM backup_worker_status`).Scan(&result.WorkerSeenAt); err != nil {
		return result, err
	}
	rows, err := s.pool.Query(ctx, `SELECT d.name,d.enabled,d.ready,d.problem,d.location,d.free_bytes,d.used_bytes,
	    COALESCE(r.snapshots,0),r.last_success_at,r.last_verified_at,d.next_run_at
	    FROM backup_destinations d LEFT JOIN backup_repositories r ON r.destination=d.name AND r.location=d.location
	    ORDER BY d.name`)
	if err != nil {
		return result, err
	}
	if result.Destinations, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Destination]); err != nil {
		return result, err
	}
	rows, err = s.pool.Query(ctx, `SELECT name, known, free_bytes, total_bytes, problem FROM backup_locations ORDER BY name`)
	if err != nil {
		return result, err
	}
	if result.Locations, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Location]); err != nil {
		return result, err
	}
	rows, err = s.pool.Query(ctx, `SELECT `+jobColumns+` FROM backup_jobs ORDER BY created_at DESC, id DESC LIMIT 30`)
	if err != nil {
		return result, err
	}
	result.Jobs, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Job])
	return result, err
}

func (s *Store) SaveSchedule(ctx context.Context, schedule Schedule) error {
	if schedule.Hour < 0 || schedule.Hour > 23 || schedule.Minute < 0 || schedule.Minute > 59 ||
		schedule.KeepDaily < 1 || schedule.KeepDaily > 3650 || schedule.KeepWeekly < 1 || schedule.KeepWeekly > 520 ||
		schedule.KeepMonthly < 1 || schedule.KeepMonthly > 120 || schedule.UploadLimitKBps < 0 || schedule.UploadLimitKBps > 10000000 {
		return ErrInvalid
	}
	_, err := s.pool.Exec(ctx, `UPDATE backup_schedule SET enabled=$1, hour=$2, minute=$3,
	    keep_daily=$4, keep_weekly=$5, keep_monthly=$6, upload_limit_kbps=$7`,
		schedule.Enabled, schedule.Hour, schedule.Minute, schedule.KeepDaily, schedule.KeepWeekly,
		schedule.KeepMonthly, schedule.UploadLimitKBps)
	return err
}

func (s *Store) SaveDestination(ctx context.Context, name string, enabled bool, location string) error {
	if !validDestination(name) || (location != "" && (name != "folder" || !locationName.MatchString(location))) {
		return ErrInvalid
	}
	_, err := s.pool.Exec(ctx, `UPDATE backup_destinations SET enabled=$2, location=$3 WHERE name=$1`, name, enabled, location)
	return err
}

func validDestination(name string) bool { return name == "folder" || name == "gdrive" }

func (s *Store) Enqueue(ctx context.Context, kind, destination, requestedBy string) (Job, error) {
	var job Job
	var user pgtype.UUID
	if (kind != "backup" && kind != "verify") || !validDestination(destination) ||
		(requestedBy != "" && user.Scan(requestedBy) != nil) {
		return job, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, `INSERT INTO backup_jobs (kind,destination,requested_by)
	    VALUES ($1,$2,$3) RETURNING `+jobColumns, kind, destination, user)
	if err == nil {
		job, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Job])
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.ConstraintName == "backup_jobs_one_pending":
			err = ErrAlreadyQueued
		case pgErr.Code == "23503":
			err = ErrInvalid
		}
	}
	return job, err
}

func (s *Store) Cancel(ctx context.Context, id string) error {
	var uuid pgtype.UUID
	if id == "" || uuid.Scan(id) != nil {
		return ErrInvalid
	}
	tag, err := s.pool.Exec(ctx, `UPDATE backup_jobs SET cancel_requested_at=COALESCE(cancel_requested_at,now())
	    WHERE id=$1 AND state IN ('queued','running')`, uuid)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}
