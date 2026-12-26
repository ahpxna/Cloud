package admin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"family-photo-cloud/internal/storage"
	"family-photo-cloud/internal/upload"

	"github.com/jackc/pgx/v5"
)

// ---------------------------------------------------------------- uploads

type stuckUpload struct {
	ID        string    `json:"id"`
	Owner     string    `json:"owner"`
	MediaType string    `json:"media_type"`
	Bytes     int64     `json:"bytes"`
	Received  int64     `json:"received_bytes"`
	State     string    `json:"state"`
	Error     string    `json:"error_code"`
	UpdatedAt time.Time `json:"updated_at"`
}

// uploads lists what needs attention: failed, or without progress for an hour.
func (api *API) uploads(_ http.ResponseWriter, r request) (any, error) {
	rows, err := api.Pool.Query(r.Context(), `
        SELECT session.id::text, COALESCE(person.display_name, person.email), session.media_type,
               session.expected_size, session.received_size, session.state,
               COALESCE(session.last_error_code, ''), session.updated_at
        FROM upload_sessions AS session JOIN users AS person ON person.id = session.owner_id
        WHERE session.state IN ('failed', 'quarantined')
           OR (session.state NOT IN ('available', 'expired') AND session.updated_at < now() - interval '1 hour')
        ORDER BY session.updated_at DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	uploads, err := pgx.CollectRows(rows, pgx.RowToStructByPos[stuckUpload])
	if err != nil {
		return nil, err
	}
	return map[string]any{"uploads": uploads}, nil
}

func uploadProblem(err error) error {
	switch {
	case errors.Is(err, upload.ErrNotFound):
		return refuse(http.StatusNotFound, "not_found", "there is no such upload")
	case errors.Is(err, upload.ErrUploadResourceInconsistent):
		return refuse(http.StatusConflict, "upload_incomplete", "the bytes are not all here; send the photo again")
	case errors.Is(err, upload.ErrInvalidState), errors.Is(err, upload.ErrAlreadyReceived):
		return refuse(http.StatusConflict, "upload_moved_on", "the upload has changed; look again")
	}
	return err
}

func (api *API) retryUpload(_ http.ResponseWriter, r request) (any, error) {
	if err := api.Gateway.VerifyAgain(r.Context(), r.PathValue("id")); err != nil {
		return nil, uploadProblem(err)
	}
	api.record(r.Context(), r.who, "upload.retry", map[string]any{"upload": r.PathValue("id")})
	return nil, nil
}

func (api *API) removeUpload(_ http.ResponseWriter, r request) (any, error) {
	if err := api.Gateway.RemoveUpload(r.Context(), r.PathValue("id")); err != nil {
		return nil, uploadProblem(err)
	}
	api.record(r.Context(), r.who, "upload.remove", map[string]any{"upload": r.PathValue("id")})
	return nil, nil
}

// ---------------------------------------------------------------- file check

// check verifies the stored size and hash of each original.
type check struct {
	Running    bool         `json:"running"`
	StartedAt  *time.Time   `json:"started_at"`
	FinishedAt *time.Time   `json:"finished_at"`
	Total      int64        `json:"total"`
	Done       int64        `json:"done"`
	Missing    int64        `json:"missing"`
	WrongHash  int64        `json:"wrong_hash"`
	WrongSize  int64        `json:"wrong_size"`
	Offline    int64        `json:"offline"`
	Error      string       `json:"error,omitempty"`
	Problems   []checkIssue `json:"problems"`
	stop       context.CancelFunc
}

type checkIssue struct {
	Asset   string `json:"asset"`
	Drive   string `json:"drive"`
	Problem string `json:"problem"`
}

func (api *API) checkStatus(http.ResponseWriter, request) (any, error) {
	api.mu.Lock()
	defer api.mu.Unlock()
	status := api.check
	status.Problems = append([]checkIssue{}, status.Problems...)
	return status, nil
}

func (api *API) startCheck(w http.ResponseWriter, r request) (any, error) {
	ctx, stop := context.WithCancel(api.Context)
	now := time.Now()
	api.mu.Lock()
	if api.check.Running {
		api.mu.Unlock()
		stop()
		return nil, refuse(http.StatusConflict, "check_running", "the check is already running")
	}
	api.check = check{Running: true, StartedAt: &now, stop: stop}
	api.mu.Unlock()
	api.record(r.Context(), r.who, "check.start", nil)
	go func() {
		defer stop()
		err := api.checkFiles(ctx)
		now := time.Now()
		api.mu.Lock()
		defer api.mu.Unlock()
		api.check.Running = false
		api.check.FinishedAt = &now
		if ctx.Err() != nil {
			api.check.Error = "stopped"
		} else if err != nil {
			api.check.Error = "failed"
			api.Logger.Error("check photo files", "error", err)
		}
	}()
	return api.checkStatus(w, r)
}

func (api *API) stopCheck(http.ResponseWriter, request) (any, error) {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.check.stop != nil {
		api.check.stop()
	}
	return nil, nil
}

type storedFile struct {
	ID     string
	Key    string
	Volume string
	Bytes  int64
	Hash   []byte
}

func (api *API) checkFiles(ctx context.Context) error {
	var total int64
	if err := api.Pool.QueryRow(ctx, `SELECT count(*) FROM assets WHERE deleted_at IS NULL`).Scan(&total); err != nil {
		return err
	}
	api.mu.Lock()
	api.check.Total = total
	api.mu.Unlock()
	last := "00000000-0000-0000-0000-000000000000"
	for {
		rows, err := api.Pool.Query(ctx, `
            SELECT id::text, storage_key, volume, stored_size, stored_sha256 FROM assets
            WHERE deleted_at IS NULL AND id > $1::uuid ORDER BY id LIMIT 500`, last)
		if err != nil {
			return err
		}
		files, err := pgx.CollectRows(rows, pgx.RowToStructByPos[storedFile])
		if err != nil {
			return err
		}
		if len(files) == 0 {
			return nil
		}
		for _, file := range files {
			problem := api.checkFile(ctx, file)
			if problem != "" {
				// It may have moved or been deleted since the list was read.
				err := api.Pool.QueryRow(ctx, `
                    SELECT volume FROM assets WHERE id = $1::uuid AND deleted_at IS NULL`, file.ID).Scan(&file.Volume)
				if errors.Is(err, pgx.ErrNoRows) {
					problem = ""
				} else if err != nil {
					return err
				} else {
					problem = api.checkFile(ctx, file)
				}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			api.noteFile(file, problem)
		}
		last = files[len(files)-1].ID
	}
}

func (api *API) checkFile(ctx context.Context, file storedFile) string {
	path, err := api.Volumes.Path(file.Volume, file.Key)
	if errors.Is(err, storage.ErrDriveOffline) || errors.Is(err, storage.ErrUnknownDrive) {
		return "offline"
	}
	if err != nil {
		return "missing"
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "missing"
	}
	if info.Size() != file.Bytes {
		return "wrong_size"
	}
	if len(file.Hash) != 32 {
		return "wrong_hash"
	}
	if err := storage.CheckFile(ctx, path, [32]byte(file.Hash), file.Bytes); err != nil {
		if errors.Is(err, storage.ErrDamaged) {
			return "wrong_hash"
		}
		return "missing"
	}
	return ""
}

func (api *API) noteFile(file storedFile, problem string) {
	api.mu.Lock()
	defer api.mu.Unlock()
	api.check.Done++
	switch problem {
	case "":
		return
	case "offline":
		api.check.Offline++
		return
	case "missing":
		api.check.Missing++
	case "wrong_size":
		api.check.WrongSize++
	case "wrong_hash":
		api.check.WrongHash++
	}
	if len(api.check.Problems) < 100 {
		api.check.Problems = append(api.check.Problems, checkIssue{Asset: file.ID, Drive: file.Volume, Problem: problem})
	}
}

// rebuildPreviews reads every photo again and draws the previews that are
// missing.
func (api *API) rebuildPreviews(_ http.ResponseWriter, r request) (any, error) {
	command, err := api.Pool.Exec(r.Context(), `
        UPDATE assets SET metadata_version = 0 WHERE deleted_at IS NULL AND metadata_version > 0`)
	if err != nil {
		return nil, err
	}
	api.record(r.Context(), r.who, "previews.rebuild", nil)
	api.Gateway.Wake()
	return map[string]any{"photos": command.RowsAffected()}, nil
}

// ---------------------------------------------------------------- logs

func (api *API) logs(_ http.ResponseWriter, r request) (any, error) {
	level := slog.LevelDebug
	if raw := r.URL.Query().Get("level"); raw != "" {
		if err := level.UnmarshalText([]byte(raw)); err != nil {
			return nil, refuse(http.StatusBadRequest, "invalid_request", "unknown level")
		}
	}
	return map[string]any{"lines": api.Logs.Lines(level, r.URL.Query().Get("q"), 300)}, nil
}

type event struct {
	ID     int64           `json:"id"`
	At     time.Time       `json:"at"`
	Actor  string          `json:"actor"`
	Action string          `json:"action"`
	Detail json.RawMessage `json:"detail"`
}

func (api *API) events(_ http.ResponseWriter, r request) (any, error) {
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	rows, err := api.Pool.Query(r.Context(), `
        SELECT event.id, event.occurred_at, COALESCE(person.display_name, person.email), event.action, event.detail
        FROM admin_events AS event JOIN users AS person ON person.id = event.actor_id
        WHERE $1 = 0 OR event.id < $1 ORDER BY event.id DESC LIMIT 50`, before)
	if err != nil {
		return nil, err
	}
	events, err := pgx.CollectRows(rows, pgx.RowToStructByPos[event])
	if err != nil {
		return nil, err
	}
	return map[string]any{"events": events}, nil
}

// debugBundle is one file to send to whoever helps. It names no people and no
// photos.
func (api *API) debugBundle(w http.ResponseWriter, r request) (any, error) {
	overview, err := api.overview(w, r)
	if err != nil {
		return nil, err
	}
	check, _ := api.checkStatus(w, r)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="family-cloud-debug.json"`)
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(map[string]any{
		"created_at": time.Now().UTC(), "overview": overview, "settings": api.Settings.Values(),
		"file_check": check, "log": api.Logs.Lines(slog.LevelDebug, "", logLines),
	})
	return nil, answered
}

func (api *API) restart(_ http.ResponseWriter, r request) (any, error) {
	api.record(r.Context(), r.who, "server.restart", nil)
	time.AfterFunc(500*time.Millisecond, api.Restart)
	return nil, nil
}
