// Package admin is the owner's control panel: drives, load balancer, backups,
// people, settings and diagnostics. It never shows anyone's photos.
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"sync"
	"time"

	"family-photo-cloud/internal/account"
	"family-photo-cloud/internal/auth"
	"family-photo-cloud/internal/backup"
	"family-photo-cloud/internal/gateway"
	"family-photo-cloud/internal/library"
	"family-photo-cloud/internal/settings"
	"family-photo-cloud/internal/storage"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// unlockTime is how long the password check allows changes.
const unlockTime = 10 * time.Minute

type Config struct {
	Pool     *pgxpool.Pool
	People   *account.AdminRepository // runs as the account administration role
	Volumes  *storage.Set
	Settings *settings.Live
	Backups  *backup.Store
	Logs     *LogBuffer
	Logger   *slog.Logger
	Gateway  gateway.Operations
	Version  string
	// Restart ends the process; the container manager starts it again.
	Restart func()
	// Context ends background checks when the gateway stops.
	Context context.Context
}

type API struct {
	Config
	mux     *http.ServeMux
	started time.Time

	mu       sync.Mutex
	unlocked map[string]time.Time // by session
	check    check
}

// New serves /v1/admin/. The caller authenticates; New checks the admin role.
func New(config Config) http.Handler {
	api := &API{Config: config, mux: http.NewServeMux(), started: time.Now(), unlocked: map[string]time.Time{}}
	read := func(pattern string, handle handler) {
		api.mux.Handle("GET /v1/admin/"+pattern, api.guard(false, handle))
	}
	change := func(pattern string, handle handler) {
		method, path, _ := cut(pattern)
		api.mux.Handle(method+" /v1/admin/"+path, api.guard(true, handle))
	}
	read("session", api.session)
	api.mux.Handle("POST /v1/admin/unlock", api.guard(false, api.unlock))
	read("overview", api.overview)

	read("drives", api.drives)
	change("POST drives", api.adoptDrive)
	change("PUT drives/{name}/state", api.setDriveState)
	change("POST drives/{name}/test", api.testDrive)
	change("POST drives/{name}/release", api.releaseDrive)
	change("DELETE drives/{name}", api.forgetDrive)
	change("POST balancer", api.controlBalancer)

	read("backups", api.backups)
	change("PUT backups/schedule", api.saveSchedule)
	change("PUT backups/destinations/{name}", api.saveDestination)
	change("POST backups/jobs", api.startBackup)
	change("DELETE backups/jobs/{id}", api.cancelBackup)

	read("people", api.people)
	change("POST people", api.createPerson)
	change("PUT people/{id}/role", api.setRole)
	change("PUT people/{id}/quota", api.setQuota)
	change("POST people/{id}/{action}", api.personAction)

	read("settings", api.settings)
	change("PATCH settings", api.saveSettings)

	read("uploads", api.uploads)
	change("POST uploads/{id}/retry", api.retryUpload)
	change("DELETE uploads/{id}", api.removeUpload)
	read("check", api.checkStatus)
	change("POST check", api.startCheck)
	change("DELETE check", api.stopCheck)
	change("POST previews", api.rebuildPreviews)
	read("logs", api.logs)
	read("events", api.events)
	read("debug-bundle", api.debugBundle)
	change("POST restart", api.restart)
	return api.mux
}

func cut(pattern string) (method, path string, ok bool) {
	for i, r := range pattern {
		if r == ' ' {
			return pattern[:i], pattern[i+1:], true
		}
	}
	return "", pattern, false
}

// request is one call by a verified admin.
type request struct {
	*http.Request
	who auth.Principal
}

// handler returns what to answer as JSON; nil answers 204.
type handler func(w http.ResponseWriter, r request) (any, error)

// problem is an error the panel can explain.
type problem struct {
	status int
	code   string
	detail string
}

func (p *problem) Error() string { return p.code }

func refuse(status int, code, detail string) error { return &problem{status, code, detail} }

// answered means the handler has written the response itself.
var answered = errors.New("answered")

func (api *API) guard(change bool, handle handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		who, ok := auth.PrincipalFrom(r.Context())
		if !ok || who.SessionID == "" {
			writeProblem(w, http.StatusUnauthorized, "unauthorized", "sign in first")
			return
		}
		// The role comes from the database, so a demotion works at once.
		var admin bool
		if err := api.Pool.QueryRow(r.Context(), `
            SELECT role = 'admin' AND state = 'active' FROM users WHERE id = $1::uuid`, who.UserID).Scan(&admin); err != nil {
			api.Logger.Error("check admin role", "error", err)
			writeProblem(w, http.StatusServiceUnavailable, "database_unavailable", "the database does not answer")
			return
		}
		if !admin {
			writeProblem(w, http.StatusNotFound, "not_found", "not found")
			return
		}
		if change && time.Now().After(api.unlockedUntil(who.SessionID)) {
			writeProblem(w, http.StatusForbidden, "admin_locked", "enter your password to make changes")
			return
		}
		answer, err := handle(w, request{r, who})
		var known *problem
		switch {
		case errors.Is(err, answered):
		case errors.As(err, &known):
			writeProblem(w, known.status, known.code, known.detail)
		case err != nil:
			if r.Context().Err() == nil {
				api.Logger.Error("admin request", "path", r.Pattern, "error", err)
			}
			writeProblem(w, http.StatusInternalServerError, "admin_failed", "the server could not do that; see the log")
		case answer == nil:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(answer)
		}
	})
}

func writeProblem(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "code": code, "detail": detail})
}

func (r request) decode(destination any) error {
	decoder := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return refuse(http.StatusBadRequest, "invalid_request", "the request is not valid")
	}
	return nil
}

// record adds a change to the history. Details carry no names, addresses or
// secrets.
func (api *API) record(ctx context.Context, who auth.Principal, action string, detail map[string]any) {
	if err := record(ctx, api.Pool, who, action, detail); err != nil {
		api.Logger.Error("record admin change", "action", action, "actor", who.UserID, "error", err)
	}
}

type execer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

func record(ctx context.Context, db execer, who auth.Principal, action string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	encoded, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = db.Exec(context.WithoutCancel(ctx), `
        INSERT INTO admin_events (actor_id, action, detail) VALUES ($1::uuid, $2, $3::jsonb)`,
		who.UserID, action, string(encoded))
	return err
}

// ---------------------------------------------------------------- password

func (api *API) unlockedUntil(session string) time.Time {
	api.mu.Lock()
	defer api.mu.Unlock()
	return api.unlocked[session]
}

func (api *API) session(_ http.ResponseWriter, r request) (any, error) {
	left := time.Until(api.unlockedUntil(r.who.SessionID))
	return map[string]any{"unlocked_seconds": max(0, int(left.Seconds()))}, nil
}

func (api *API) unlock(w http.ResponseWriter, r request) (any, error) {
	var body struct {
		Password string `json:"password"`
	}
	if err := r.decode(&body); err != nil {
		return nil, err
	}
	if !api.Gateway.CheckPassword(w, r.Request, r.who, body.Password) {
		return nil, answered
	}
	now := time.Now()
	api.mu.Lock()
	for session, until := range api.unlocked {
		if now.After(until) {
			delete(api.unlocked, session)
		}
	}
	api.unlocked[r.who.SessionID] = now.Add(unlockTime)
	api.mu.Unlock()
	return api.session(w, r)
}

// ---------------------------------------------------------------- overview

func (api *API) overview(_ http.ResponseWriter, r request) (any, error) {
	ctx := r.Context()
	var facts struct {
		DatabaseBytes int64 `json:"database_bytes"`
		Schema        int64 `json:"schema_version"`
		Photos        int64 `json:"photos"`
		PhotoBytes    int64 `json:"photo_bytes"`
		People        int64 `json:"people"`
		Waiting       int64 `json:"uploads_waiting"`
		Failed        int64 `json:"uploads_failed"`
		Unread        int64 `json:"photos_waiting"`
	}
	asked := time.Now()
	if err := api.Pool.QueryRow(ctx, `SELECT pg_database_size(current_database())`).Scan(&facts.DatabaseBytes); err != nil {
		return nil, err
	}
	latency := time.Since(asked)
	if err := api.Pool.QueryRow(ctx, `
        SELECT (SELECT max(version) FROM schema_migrations),
               (SELECT count(*) FROM assets WHERE deleted_at IS NULL),
               (SELECT COALESCE(sum(byte_size), 0) FROM assets WHERE deleted_at IS NULL),
               (SELECT count(*) FROM users WHERE state = 'active'),
               (SELECT count(*) FROM upload_sessions WHERE state IN ('received', 'verifying', 'verified', 'committing')),
               (SELECT count(*) FROM upload_sessions WHERE state = 'failed'),
               (SELECT count(*) FROM assets WHERE deleted_at IS NULL AND metadata_version < $1)`,
		library.MetadataVersion).Scan(&facts.Schema, &facts.Photos, &facts.PhotoBytes, &facts.People,
		&facts.Waiting, &facts.Failed, &facts.Unread); err != nil {
		return nil, err
	}
	backups, err := api.Backups.Overview(ctx)
	if err != nil {
		return nil, err
	}
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	return map[string]any{
		"version": api.Version, "uptime_seconds": int(time.Since(api.started).Seconds()),
		"memory_bytes": memory.Sys, "database_ms": float64(latency.Microseconds()) / 1000,
		"counts": facts, "drives": api.Volumes.Volumes(), "detected": api.Volumes.Detected(),
		"balancer": api.Gateway.Balancer.Status(), "uploads_paused": api.Settings.Values().UploadsPaused,
		"backups": backups,
	}, nil
}

// ---------------------------------------------------------------- drives

func (api *API) drives(_ http.ResponseWriter, r request) (any, error) {
	if err := api.Volumes.Refresh(r.Context()); err != nil {
		return nil, err
	}
	return map[string]any{
		"drives": api.Volumes.Volumes(), "detected": api.Volumes.Detected(),
		"balancer": api.Gateway.Balancer.Status(),
	}, nil
}

func driveProblem(err error) error {
	var cannot *storage.ProblemError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &cannot):
		return refuse(http.StatusConflict, "drive_"+string(cannot.Problem), "the drive cannot be used")
	case errors.Is(err, storage.ErrDriveInUse):
		return refuse(http.StatusConflict, "drive_in_use", "the drive still holds photos or is connected")
	case errors.Is(err, storage.ErrDriveOffline):
		return refuse(http.StatusConflict, "drive_offline", "the drive is not connected")
	case errors.Is(err, storage.ErrUnknownDrive):
		return refuse(http.StatusNotFound, "drive_unknown", "there is no such drive")
	case errors.Is(err, storage.ErrDamaged):
		return refuse(http.StatusConflict, "drive_damaged", "the drive returned different bytes than were written")
	}
	return err
}

func (api *API) adoptDrive(_ http.ResponseWriter, r request) (any, error) {
	var body struct {
		Name string `json:"name"`
	}
	if err := r.decode(&body); err != nil {
		return nil, err
	}
	var id string
	if err := api.Pool.QueryRow(r.Context(), `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		return nil, err
	}
	if err := driveProblem(api.Volumes.Adopt(r.Context(), body.Name, id)); err != nil {
		return nil, err
	}
	api.record(r.Context(), r.who, "drive.add", map[string]any{"drive": body.Name})
	api.Gateway.Balancer.Wake()
	return nil, nil
}

func (api *API) setDriveState(_ http.ResponseWriter, r request) (any, error) {
	var body struct {
		State storage.State `json:"state"`
	}
	if err := r.decode(&body); err != nil {
		return nil, err
	}
	name := r.PathValue("name")
	if body.State != storage.Active && body.State != storage.ReadOnly && body.State != storage.Draining {
		return nil, refuse(http.StatusBadRequest, "invalid_request", "unknown drive state")
	}
	if body.State != storage.Active {
		// Without another drive to write to, every upload would fail.
		other := false
		for _, drive := range api.Volumes.Volumes() {
			other = other || (drive.Name != name && drive.Online && drive.State == storage.Active)
		}
		if !other {
			return nil, refuse(http.StatusConflict, "drive_last", "no other connected drive takes new photos")
		}
	}
	if err := driveProblem(api.Volumes.SetState(r.Context(), name, body.State)); err != nil {
		return nil, err
	}
	api.record(r.Context(), r.who, "drive.state", map[string]any{"drive": name, "state": body.State})
	api.Gateway.Balancer.Wake()
	return nil, nil
}

func (api *API) testDrive(_ http.ResponseWriter, r request) (any, error) {
	speed, err := api.Volumes.Test(r.Context(), r.PathValue("name"))
	if err != nil {
		if known := driveProblem(err); known != err {
			return nil, known
		}
		api.Logger.Error("test drive", "drive", r.PathValue("name"), "error", err)
		return nil, refuse(http.StatusConflict, "drive_test_failed", "the drive could not be written or read")
	}
	return speed, nil
}

func (api *API) releaseDrive(_ http.ResponseWriter, r request) (any, error) {
	name := r.PathValue("name")
	if err := driveProblem(api.Volumes.Release(r.Context(), name)); err != nil {
		return nil, err
	}
	api.record(r.Context(), r.who, "drive.remove", map[string]any{"drive": name})
	return nil, nil
}

func (api *API) forgetDrive(_ http.ResponseWriter, r request) (any, error) {
	name := r.PathValue("name")
	if err := driveProblem(api.Volumes.Forget(r.Context(), name)); err != nil {
		return nil, err
	}
	api.record(r.Context(), r.who, "drive.forget", map[string]any{"drive": name})
	return nil, nil
}

func (api *API) controlBalancer(_ http.ResponseWriter, r request) (any, error) {
	var body struct {
		Run bool `json:"run"`
	}
	if err := r.decode(&body); err != nil {
		return nil, err
	}
	action := "balancer.stop"
	if body.Run {
		action = "balancer.run"
		api.Gateway.Balancer.RunNow()
	} else {
		api.Gateway.Balancer.Stop()
	}
	api.record(r.Context(), r.who, action, nil)
	return api.Gateway.Balancer.Status(), nil
}

// ---------------------------------------------------------------- backups

func backupProblem(err error) error {
	switch {
	case errors.Is(err, backup.ErrInvalid):
		return refuse(http.StatusBadRequest, "invalid_request", "invalid backup settings")
	case errors.Is(err, backup.ErrAlreadyQueued):
		return refuse(http.StatusConflict, "backup_busy", "this job is already waiting or running")
	case errors.Is(err, backup.ErrNotFound):
		return refuse(http.StatusNotFound, "backup_finished", "the job has already ended")
	}
	return err
}

func (api *API) backups(_ http.ResponseWriter, r request) (any, error) {
	return api.Backups.Overview(r.Context())
}

func (api *API) saveSchedule(_ http.ResponseWriter, r request) (any, error) {
	var schedule backup.Schedule
	if err := r.decode(&schedule); err != nil {
		return nil, err
	}
	if err := api.Backups.SaveSchedule(r.Context(), schedule); err != nil {
		return nil, backupProblem(err)
	}
	api.record(r.Context(), r.who, "backup.schedule", map[string]any{"schedule": schedule})
	return nil, nil
}

func (api *API) saveDestination(_ http.ResponseWriter, r request) (any, error) {
	var body struct {
		Enabled  bool   `json:"enabled"`
		Location string `json:"location"`
	}
	if err := r.decode(&body); err != nil {
		return nil, err
	}
	name := r.PathValue("name")
	if err := api.Backups.SaveDestination(r.Context(), name, body.Enabled, body.Location); err != nil {
		return nil, backupProblem(err)
	}
	api.record(r.Context(), r.who, "backup.destination", map[string]any{"destination": name, "enabled": body.Enabled, "location": body.Location})
	return nil, nil
}

func (api *API) startBackup(_ http.ResponseWriter, r request) (any, error) {
	var body struct {
		Kind        string `json:"kind"`
		Destination string `json:"destination"`
	}
	if err := r.decode(&body); err != nil {
		return nil, err
	}
	job, err := api.Backups.Enqueue(r.Context(), body.Kind, body.Destination, r.who.UserID)
	if err != nil {
		return nil, backupProblem(err)
	}
	api.record(r.Context(), r.who, "backup.start", map[string]any{"kind": body.Kind, "destination": body.Destination})
	return job, nil
}

func (api *API) cancelBackup(_ http.ResponseWriter, r request) (any, error) {
	if err := api.Backups.Cancel(r.Context(), r.PathValue("id")); err != nil {
		return nil, backupProblem(err)
	}
	api.record(r.Context(), r.who, "backup.cancel", nil)
	return nil, nil
}

// ---------------------------------------------------------------- settings

func (api *API) settings(http.ResponseWriter, request) (any, error) {
	return map[string]any{
		"values": api.Settings.Values(), "defaults": api.Settings.Defaults(),
		"changed": api.Settings.Changed(), "ranges": settings.Ranges,
	}, nil
}

func (api *API) saveSettings(w http.ResponseWriter, r request) (any, error) {
	var change map[string]json.RawMessage
	if err := r.decode(&change); err != nil {
		return nil, err
	}
	if len(change) == 0 {
		return nil, refuse(http.StatusBadRequest, "invalid_request", "nothing to change")
	}
	err := api.Settings.Save(r.Context(), r.who.UserID, change, func(tx pgx.Tx) error {
		return record(r.Context(), tx, r.who, "settings.change", map[string]any{"settings": change})
	})
	var invalid *settings.InvalidError
	if errors.As(err, &invalid) {
		return nil, refuse(http.StatusBadRequest, "setting_invalid", invalid.Key)
	}
	if err != nil {
		return nil, err
	}
	api.Gateway.Balancer.Wake()
	return api.settings(w, r)
}
