package backup

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

const workerLock int64 = 7042026082402

type Config struct {
	MediaRoot, VolumesRoot, BackupRoot   string
	WorkRoot, StatusRoot                 string
	PasswordFile, RcloneConfig           string
	ManifestRoot, KeyringRoot, AuditRoot string
	AllowSameDisk                        bool
	Timezone                             *time.Location
}

type worker struct {
	cfg   Config
	store *Store
}

type jobError struct{ code, detail string }

func (e jobError) Error() string        { return e.code }
func failure(code, detail string) error { return jobError{code, detail} }

func problemCode(err error) string {
	if err == nil {
		return ""
	}
	var problem jobError
	if errors.As(err, &problem) {
		return problem.code
	}
	return "worker_error"
}

// Run holds the advisory lock on a dedicated connection for the life of all jobs.
func Run(ctx context.Context, pool *pgxpool.Pool, cfg Config) error {
	lock, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	if err != nil {
		return failure("database_unavailable", "Could not connect to PostgreSQL.")
	}
	defer lock.Close(context.Background())
	var acquired bool
	if err := lock.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, workerLock).Scan(&acquired); err != nil || !acquired {
		return failure("worker_lock", "Could not acquire the backup worker database lock.")
	}

	w := worker{cfg: cfg, store: NewStore(pool)}
	if w.cfg.Timezone == nil {
		w.cfg.Timezone = time.UTC
	}
	if _, err := pool.Exec(ctx, `UPDATE backup_jobs
	    SET state='failed', finished_at=now(), error_code='interrupted', error_detail='The backup worker restarted.'
	    WHERE state='running'`); err != nil {
		return failure("database_unavailable", "Could not recover interrupted jobs.")
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	destinationErrors := make(chan error, 2)
	for _, name := range []string{"folder", "gdrive"} {
		wg.Go(func() {
			if err := w.runDestination(ctx, name); err != nil {
				destinationErrors <- err
			}
		})
		wg.Go(func() { w.reportDestination(ctx, name) })
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	var lastReport time.Time
	for {
		poll, stop := context.WithTimeout(ctx, 4*time.Second)
		err := lock.Ping(poll)
		if err == nil && time.Since(lastReport) >= 30*time.Second {
			if err := w.report(poll); err != nil {
				log.Print("Backup heartbeat could not be recorded.")
			} else {
				lastReport = time.Now()
			}
		}
		stop()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return failure("worker_lock", "Lost the backup worker database connection.")
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-destinationErrors:
			return err
		case <-ticker.C:
		}
	}
}

func (w worker) report(ctx context.Context) error {
	if _, err := w.store.pool.Exec(ctx, `UPDATE backup_worker_status SET seen_at=now()`); err != nil {
		return err
	}
	locations, err := w.locations(ctx)
	if err != nil {
		return err
	}
	tx, err := w.store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM backup_locations`); err != nil {
		return err
	}
	for _, loc := range locations {
		if _, err := tx.Exec(ctx, `INSERT INTO backup_locations VALUES ($1,$2,$3,$4,$5)`,
			loc.Name, loc.Known, loc.FreeBytes, loc.TotalBytes, loc.Problem); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	var success *time.Time
	if err := w.store.pool.QueryRow(ctx, `SELECT max(last_success_at) FROM backup_repositories`).Scan(&success); err != nil {
		return err
	}
	if success == nil {
		return nil
	}
	path := filepath.Join(w.cfg.StatusRoot, "last-success")
	temp := path + ".tmp"
	if err := os.WriteFile(temp, []byte(strconv.FormatInt(success.Unix(), 10)+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(temp, path)
}

type targetSettings struct {
	enabled                   bool
	location                  string
	lastScheduled             pgtype.Date
	repositoryID              *string
	known                     bool
	lastSuccess, lastVerified *time.Time
}

func (w worker) target(ctx context.Context, name string) (targetSettings, error) {
	var settings targetSettings
	err := w.store.pool.QueryRow(ctx, `SELECT d.enabled,d.location,d.last_scheduled_on,
	    r.repository_id,r.destination IS NOT NULL,r.last_success_at,r.last_verified_at
	    FROM backup_destinations d LEFT JOIN backup_repositories r ON r.destination=d.name AND r.location=d.location
	    WHERE d.name=$1`, name).Scan(&settings.enabled, &settings.location, &settings.lastScheduled,
		&settings.repositoryID, &settings.known, &settings.lastSuccess, &settings.lastVerified)
	return settings, err
}

func (w worker) runDestination(ctx context.Context, name string) error {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		poll, cancel := context.WithTimeout(ctx, 10*time.Second)
		var job Job
		settings, err := w.target(poll, name)
		if err == nil {
			var schedule Schedule
			schedule, err = w.store.schedule(poll)
			if err == nil {
				err = w.schedule(poll, name, settings, schedule)
			}
			if err == nil {
				job, err = w.claim(poll, name, settings)
				if err != nil {
					cancel()
					return failure("database_unavailable", "Could not claim a backup job.")
				}
			}
			if err == nil && job.ID != "" {
				cancel()
				if err := w.runJob(ctx, job, settings, schedule); err != nil {
					return err
				}
				continue
			}
		}
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("Could not poll backup destination %s.", name)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}

func (w worker) reportDestination(ctx context.Context, name string) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		poll, cancel := context.WithTimeout(ctx, 20*time.Second)
		settings, err := w.target(poll, name)
		if err == nil {
			err = w.probe(poll, name, settings)
		}
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("Could not record backup destination %s health.", name)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w worker) schedule(ctx context.Context, name string, target targetSettings, schedule Schedule) error {
	var next *time.Time
	var due pgtype.Date
	if target.enabled && schedule.Enabled {
		now := time.Now().In(w.cfg.Timezone)
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, w.cfg.Timezone)
		latest := today
		if now.Before(scheduledTime(today, schedule)) {
			latest = today.AddDate(0, 0, -1)
		}
		nextTime := scheduledTime(latest.AddDate(0, 0, 1), schedule)
		next = &nextTime
		due = pgtype.Date{Time: latest, Valid: true}
	}
	tx, err := w.store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `UPDATE backup_destinations SET next_run_at=$2
	    WHERE name=$1 AND enabled=$3 AND location=$4 AND next_run_at IS DISTINCT FROM $2`, name, next, target.enabled, target.location)
	if err != nil {
		return err
	}
	if due.Valid && (!target.lastScheduled.Valid || target.lastScheduled.Time.Format(time.DateOnly) < due.Time.Format(time.DateOnly)) {
		tag, err := tx.Exec(ctx, `UPDATE backup_destinations SET last_scheduled_on=$2
		    WHERE name=$1 AND enabled AND location=$3 AND (last_scheduled_on IS NULL OR last_scheduled_on < $2)`,
			name, due, target.location)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			if _, err := tx.Exec(ctx, `INSERT INTO backup_jobs(kind,destination) VALUES ('backup',$1) ON CONFLICT DO NOTHING`, name); err != nil {
				return err
			}
		}
	}
	if due.Valid && target.lastSuccess != nil && time.Since(*target.lastSuccess) >= 0 {
		lastCheck := target.lastVerified
		if lastCheck == nil || time.Since(*lastCheck) >= 7*24*time.Hour {
			// A failed scheduled check gets another chance tomorrow.
			if _, err := tx.Exec(ctx, `INSERT INTO backup_jobs(kind,destination)
			    SELECT 'verify', $1 WHERE NOT EXISTS (SELECT FROM backup_jobs
			    WHERE destination=$1 AND kind='verify' AND created_at >= now()-interval '24 hours')
			    ON CONFLICT DO NOTHING`, name); err != nil {
				return err
			}
		}
	}
	return tx.Commit(ctx)
}

func scheduledTime(day time.Time, schedule Schedule) time.Time {
	requested := time.Date(day.Year(), day.Month(), day.Day(), schedule.Hour, schedule.Minute, 0, 0, day.Location())
	// Resolve a skipped spring-forward time to the first valid local minute.
	for requested.Day() != day.Day() || requested.Hour()*60+requested.Minute() < schedule.Hour*60+schedule.Minute {
		requested = requested.Add(time.Minute)
	}
	return requested
}

func (w worker) claim(ctx context.Context, name string, settings targetSettings) (Job, error) {
	var job Job
	if _, err := w.store.pool.Exec(ctx, `UPDATE backup_jobs SET state='cancelled', finished_at=now()
	    WHERE destination=$1 AND state='queued' AND cancel_requested_at IS NOT NULL`, name); err != nil {
		return job, err
	}
	rows, err := w.store.pool.Query(ctx, `UPDATE backup_jobs SET state='running', started_at=now(), step='prepare'
	    WHERE id=(SELECT j.id FROM backup_jobs j JOIN backup_destinations d ON d.name=j.destination
	        WHERE j.destination=$1 AND j.state='queued' AND j.cancel_requested_at IS NULL
	          AND d.location=$2 AND d.enabled=$3 ORDER BY j.created_at,j.id LIMIT 1 FOR UPDATE OF j)
	    RETURNING `+jobColumns, name, settings.location, settings.enabled)
	if err != nil {
		return job, err
	}
	job, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Job])
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return job, err
}

func (w worker) runJob(ctx context.Context, job Job, target targetSettings, schedule Schedule) error {
	jobCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-jobCtx.Done():
				return
			case <-ticker.C:
				var stop bool
				poll, finish := context.WithTimeout(jobCtx, 2*time.Second)
				err := w.store.pool.QueryRow(poll, `SELECT j.cancel_requested_at IS NOT NULL OR
				    d.location<>$2 OR NOT d.enabled FROM backup_jobs j JOIN backup_destinations d ON d.name=j.destination
				    WHERE j.id=$1`, job.ID, target.location).Scan(&stop)
				finish()
				if err == nil && stop {
					cancel()
					return
				}
			}
		}
	}()
	err := w.execute(jobCtx, job, target, schedule)
	state, code, detail := "succeeded", "", ""
	switch {
	case ctx.Err() != nil:
		state, code, detail = "failed", "interrupted", "The backup worker stopped."
	case jobCtx.Err() != nil:
		state = "cancelled"
	case err != nil:
		state, code, detail = "failed", "worker_error", "The worker could not finish the job."
		var problem jobError
		if errors.As(err, &problem) {
			code, detail = problem.code, problem.detail
		}
	}
	cancel()
	<-done
	finish, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if _, err := w.store.pool.Exec(finish, `UPDATE backup_jobs
	    SET state=$2, finished_at=now(), error_code=$3, error_detail=$4 WHERE id=$1`,
		job.ID, state, code, detail); err != nil {
		return failure("database_unavailable", "Could not record the backup job result.")
	}
	log.Printf("Backup job %s %s %s %s.", job.Destination, job.Kind, state, code)
	return nil
}

func (w worker) step(ctx context.Context, job Job, step string) error {
	_, err := w.store.pool.Exec(ctx, `UPDATE backup_jobs SET step=$2 WHERE id=$1`, job.ID, step)
	return err
}

func (w worker) recordSuccess(ctx context.Context, job Job, target targetSettings, count int) error {
	column := "last_success_at"
	if job.Kind == "verify" {
		column = "last_verified_at"
	}
	_, err := w.store.pool.Exec(ctx, fmt.Sprintf(`UPDATE backup_repositories SET snapshots=$3,%s=now()
	    WHERE destination=$1 AND location=$2`, column), job.Destination, target.location, count)
	return err
}
