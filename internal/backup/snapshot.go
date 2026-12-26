package backup

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
)

var hashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

const snapshotFileError = "snapshot_file_error"
const recoveryKit = "/recovery-kit/recovery-kit.enc"

type asset struct {
	id, key, hash, volume, source string
	size                          int64
}

func recoveryKitInfo() (os.FileInfo, error) {
	info, err := os.Lstat(recoveryKit)
	if errors.Is(err, os.ErrNotExist) {
		return nil, failure("recovery_kit_missing", "The encrypted recovery kit is missing. Run make recovery-kit on the server.")
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("recovery kit must be a regular file")
	}
	return info, nil
}

func (w worker) execute(ctx context.Context, job Job, target targetSettings, schedule Schedule) error {
	if !target.enabled {
		return failure("destination_disabled", "The backup destination is disabled.")
	}
	if job.Kind == "verify" && target.repositoryID == nil {
		return failure("snapshot_missing", "There is no completed snapshot to verify.")
	}
	if job.Kind == "backup" {
		if _, err := recoveryKitInfo(); err != nil {
			return err
		}
	}
	r, err := w.openRepository(ctx, job.Destination, target, schedule, job.Kind == "backup")
	if err != nil {
		return err
	}
	if r.location != nil {
		defer r.location.Close()
	}
	if err := r.restic(ctx, "unlock").Run(); err != nil {
		return failure("repository_locked", "Could not clear stale backup locks.")
	}
	pending, err := r.snapshots(ctx, pendingTag)
	if err != nil {
		return failure("snapshot_list_failed", "Could not read the backup snapshot list.")
	}
	for _, snapshot := range pending {
		if err := r.restic(ctx, "forget", snapshot.ID).Run(); err != nil {
			return failure("snapshot_cleanup_failed", "Could not remove an incomplete backup snapshot.")
		}
	}
	current := filepath.Join(r.work, "current")
	if err := os.RemoveAll(current); err != nil {
		return err
	}
	if err := os.Mkdir(current, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(current)

	if job.Kind == "verify" {
		err = w.verify(ctx, job, r, current)
	} else {
		err = w.backup(ctx, job, r, current, schedule)
	}
	if err != nil {
		return err
	}
	published, err := r.snapshots(ctx, publishedTag)
	if err != nil {
		return failure("snapshot_list_failed", "Could not read the backup snapshot list.")
	}
	return w.recordSuccess(ctx, job, target, len(published))
}

func (w worker) inventory(ctx context.Context, dump string) ([]asset, []string, error) {
	tx, err := w.store.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback(ctx)
	var snapshot string
	if err := tx.QueryRow(ctx, `SELECT pg_export_snapshot()`).Scan(&snapshot); err != nil {
		return nil, nil, err
	}
	if err := childCommand(ctx, "pg_dump", "--format=custom", "--no-owner", "--no-acl",
		"--snapshot="+snapshot, "--file="+dump).Run(); err != nil {
		return nil, nil, failure("database_dump_failed", "Could not export the PostgreSQL backup.")
	}
	rows, err := tx.Query(ctx, `SELECT id::text,owner_id::text,storage_key,stored_size,encode(stored_sha256,'hex'),
	    COALESCE(to_jsonb(a)->>'volume','main') FROM assets a WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, nil, err
	}
	var inventory []asset
	for rows.Next() {
		var a asset
		var owner string
		if err := rows.Scan(&a.id, &owner, &a.key, &a.size, &a.hash, &a.volume); err != nil {
			rows.Close()
			return nil, nil, err
		}
		name := filepath.Base(a.key)
		if a.size <= 0 || !hashPattern.MatchString(a.hash) || !uuidPattern.MatchString(owner) ||
			!hashPattern.MatchString(name) || a.key != "originals/"+owner+"/"+name[:2]+"/"+name {
			rows.Close()
			return nil, nil, failure("invalid_asset", "An original has an invalid storage key.")
		}
		inventory = append(inventory, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = tx.Query(ctx, `SELECT object_key FROM signed_manifests ORDER BY id`)
	if err != nil {
		return nil, nil, err
	}
	var extra []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return nil, nil, err
		}
		name, ok := strings.CutPrefix(key, "manifests/")
		if !ok || filepath.Base(name) != name || !strings.HasPrefix(name, "manifest-") || !strings.HasSuffix(name, ".json") {
			rows.Close()
			return nil, nil, failure("manifest_missing", "A signed manifest has an invalid storage key.")
		}
		extra = append(extra, filepath.Join(w.cfg.ManifestRoot, name))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}
	if len(extra) > 0 {
		keys, err := filepath.Glob(filepath.Join(w.cfg.KeyringRoot, "*.pem"))
		if err != nil || len(keys) == 0 {
			return nil, nil, failure("manifest_missing", "The manifest public keyring is unavailable.")
		}
		extra = append(extra, keys...)
	}
	for _, pattern := range []string{"*.jsonl", "*.jsonl.sha256"} {
		audits, err := filepath.Glob(filepath.Join(w.cfg.AuditRoot, pattern))
		if err != nil {
			return nil, nil, err
		}
		extra = append(extra, audits...)
	}
	return inventory, extra, nil
}

func (w worker) locate(ctx context.Context, inventory []asset) error {
	drives, err := w.photoDrives(ctx)
	if err != nil {
		return err
	}
	for name, drive := range drives {
		if !drive.available() {
			delete(drives, name)
		}
	}
	var missing, offline string
	for i := range inventory {
		a := &inventory[i]
		drive, mounted := drives[a.volume]
		a.source = ""
		if mounted {
			path := filepath.Join(drive.root, a.key)
			info, err := os.Lstat(path)
			if err == nil && info.Mode().IsRegular() && info.Size() == a.size {
				a.source = path
				continue
			}
		}
		// A completed purge still retains its database tombstone.
		var volume string
		var deleted bool
		err := w.store.pool.QueryRow(ctx, `SELECT COALESCE(to_jsonb(a)->>'volume','main'),deleted_at IS NOT NULL
		    FROM assets a WHERE id=$1`, a.id).Scan(&volume, &deleted)
		if errors.Is(err, pgx.ErrNoRows) || deleted {
			a.source = "-"
			continue
		}
		if err != nil {
			return err
		}
		a.volume = volume
		if drive, ok := drives[volume]; ok {
			path := filepath.Join(drive.root, a.key)
			if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() == a.size {
				a.source = path
				continue
			}
		} else {
			offline = volume
		}
		missing = a.id
	}
	if offline != "" {
		if !locationName.MatchString(offline) {
			offline = ""
		}
		return failure("drive_offline", "A photo drive is unavailable. "+offline)
	}
	if missing != "" {
		return failure("asset_missing", "An original from the database dump is unavailable. "+missing)
	}
	return nil
}

func (w worker) backup(ctx context.Context, job Job, r repository, current string, schedule Schedule) error {
	if err := w.step(ctx, job, "database_dump"); err != nil {
		return err
	}
	dump := filepath.Join(current, "postgres.dump")
	inventory, extra, err := w.inventory(ctx, dump)
	if err != nil {
		return err
	}
	digest, err := fileHash(dump)
	if err != nil {
		return err
	}
	hashPath := filepath.Join(current, "postgres.sha256")
	if err := os.WriteFile(hashPath, []byte(digest+"\n"), 0o600); err != nil {
		return err
	}
	inventoryPath := filepath.Join(current, "inventory.tsv")
	list := filepath.Join(current, "files")
	if err := w.step(ctx, job, "snapshot"); err != nil {
		return err
	}
	var consistencyErr, firstFileErr error
	for pass := 0; pass < 3; pass++ {
		if pass > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		consistencyErr = w.locate(ctx, inventory)
		if consistencyErr != nil {
			if problemCode(consistencyErr) == "worker_error" {
				return consistencyErr
			}
			continue
		}
		if err := writeInventory(inventoryPath, inventory); err != nil {
			return err
		}
		sizes := make(map[string]int64, len(inventory)+len(extra)+4)
		for _, path := range append([]string{dump, hashPath, inventoryPath}, extra...) {
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() {
				return failure("manifest_missing", "A required backup input is unavailable.")
			}
			sizes[path] = info.Size()
		}
		for _, a := range inventory {
			if a.source != "-" {
				sizes[a.source] = a.size
			}
		}
		kit, err := recoveryKitInfo()
		if err != nil {
			return err
		}
		sizes[recoveryKit] = kit.Size()
		if err := writeSourceList(list, sizes); err != nil {
			return err
		}
		id, captureErr := w.capture(ctx, job, r, list)
		if captureErr != nil {
			if problemCode(captureErr) != snapshotFileError {
				return captureErr
			}
			if firstFileErr == nil {
				firstFileErr = captureErr
			}
		}
		valid := false
		if captureErr == nil {
			valid, err = r.validateSnapshot(ctx, id, sizes)
			if err != nil {
				return err
			}
		}
		if !valid {
			if id != "" && r.restic(ctx, "forget", id).Run() != nil {
				return failure("snapshot_cleanup_failed", "Could not remove an incomplete backup snapshot.")
			}
			consistencyErr = failure("asset_missing", "Could not capture all originals from the database dump.")
			continue
		}
		if err := w.step(ctx, job, "retention"); err != nil {
			return err
		}
		if err := r.restic(ctx, "tag", "--add", publishedTag, "--remove", pendingTag, id).Run(); err != nil {
			return failure("snapshot_publish_failed", "Could not publish the checked backup snapshot.")
		}
		// Keep the just-published dump even when two runs share a local day.
		if err := r.restic(ctx, "forget", "--tag", publishedTag, "--group-by=",
			"--keep-last", "1", "--keep-daily", strconv.Itoa(schedule.KeepDaily),
			"--keep-weekly", strconv.Itoa(schedule.KeepWeekly), "--keep-monthly", strconv.Itoa(schedule.KeepMonthly),
			"--prune").Run(); err != nil {
			return failure("retention_failed", "The snapshot was saved, but backup retention did not finish.")
		}
		return nil
	}
	if firstFileErr != nil {
		return firstFileErr
	}
	return consistencyErr
}

func writeInventory(path string, inventory []asset) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	out := bufio.NewWriter(file)
	for _, a := range inventory {
		if _, err := fmt.Fprintf(out, "%s\t%s\t%s\t%d\t%s\n", a.id, a.key, a.hash, a.size, a.source); err != nil {
			return err
		}
	}
	return out.Flush()
}

func writeSourceList(path string, sizes map[string]int64) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	out := bufio.NewWriter(file)
	for name := range sizes {
		if _, err := out.WriteString(name + "\x00"); err != nil {
			return err
		}
	}
	return out.Flush()
}

func (w worker) capture(ctx context.Context, job Job, r repository, list string) (string, error) {
	cmd := r.restic(ctx, "backup", "--json", "--host", "family-photo-cloud", "--tag", pendingTag, "--files-from-raw", list)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = pipe.Close()
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	fileDetail := make(chan string, 1)
	go func() {
		detail := firstResticFileError(stderr)
		_, _ = io.Copy(io.Discard, stderr)
		fileDetail <- detail
	}()
	var id string
	var lastProgress time.Time
	scanner := bufio.NewScanner(pipe)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		var event struct {
			Type           string `json:"message_type"`
			Snapshot       string `json:"snapshot_id"`
			BytesDone      int64  `json:"bytes_done"`
			TotalBytes     int64  `json:"total_bytes"`
			FilesDone      int64  `json:"files_done"`
			TotalFiles     int64  `json:"total_files"`
			Added          int64  `json:"data_added_packed"`
			ProcessedBytes int64  `json:"total_bytes_processed"`
			ProcessedFiles int64  `json:"total_files_processed"`
		}
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		switch event.Type {
		case "summary":
			id = event.Snapshot
			w.store.pool.Exec(ctx, `UPDATE backup_jobs SET done_bytes=$2,total_bytes=$2,added_bytes=$3,
			    done_files=$4,total_files=$4 WHERE id=$1`, job.ID, event.ProcessedBytes, event.Added, event.ProcessedFiles)
		case "status":
			if time.Since(lastProgress) >= time.Second {
				w.store.pool.Exec(ctx, `UPDATE backup_jobs SET done_bytes=$2,total_bytes=$3,done_files=$4,total_files=$5
				    WHERE id=$1`, job.ID, event.BytesDone, event.TotalBytes, event.FilesDone, event.TotalFiles)
				lastProgress = time.Now()
			}
		}
	}
	if scanner.Err() != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	detail := <-fileDetail
	err = cmd.Wait()
	if len(id) < 8 || len(id) > 64 || !regexpHex(id) {
		id = ""
	}
	if exitCode(err, 3) {
		return id, failure(snapshotFileError, detail)
	}
	if id != "" && err == nil && scanner.Err() == nil {
		return id, nil
	}
	return "", failure("snapshot_failed", "Could not write the encrypted backup snapshot.")
}

func firstResticFileError(stderr io.Reader) string {
	const prefix = "Restic could not read a backup input"
	scanner := bufio.NewScanner(stderr)
	for scanner.Scan() {
		var event struct {
			Type  string `json:"message_type"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(scanner.Bytes(), &event) != nil || event.Type != "error" {
			continue
		}
		// Paths and backend diagnostics can contain private data. Return only a recognized cause.
		cause := strings.ToLower(event.Error.Message)
		if separator := strings.LastIndex(cause, ": "); separator >= 0 {
			cause = cause[separator+2:]
		}
		switch cause {
		case "input/output error", "permission denied", "operation not permitted",
			"no such file or directory", "not a directory", "is a directory", "stale file handle",
			"unexpected eof", "too many open files", "file name too long", "invalid argument",
			"device or resource busy", "no such device", "no space left on device":
			return prefix + ": " + cause + "."
		}
		break
	}
	return prefix + "."
}

func regexpHex(value string) bool {
	return strings.IndexFunc(value, func(r rune) bool {
		return !strings.ContainsRune("0123456789abcdef", r)
	}) == -1
}

func (r repository) validateSnapshot(ctx context.Context, id string, sizes map[string]int64) (bool, error) {
	cmd := r.restic(ctx, "ls", "--json", id)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	if err := cmd.Start(); err != nil {
		return false, err
	}
	scanner := bufio.NewScanner(pipe)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	valid := true
	for scanner.Scan() {
		var node struct {
			Kind string `json:"struct_type"`
			Type string `json:"type"`
			Path string `json:"path"`
			Size int64  `json:"size"`
		}
		if json.Unmarshal(scanner.Bytes(), &node) != nil {
			valid = false
			continue
		}
		if node.Kind == "snapshot" || node.Type == "dir" {
			continue
		}
		if expected, ok := sizes[node.Path]; !ok || node.Type != "file" || expected != node.Size {
			valid = false
		}
		delete(sizes, node.Path)
	}
	if scanner.Err() != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if cmd.Wait() != nil || scanner.Err() != nil {
		return false, failure("snapshot_read_failed", "Could not inspect the encrypted backup snapshot.")
	}
	return valid && len(sizes) == 0, nil
}

func (w worker) verify(ctx context.Context, job Job, r repository, current string) error {
	snapshots, err := r.snapshots(ctx, publishedTag)
	if err != nil || len(snapshots) == 0 {
		return failure("snapshot_missing", "There is no completed snapshot to verify.")
	}
	slices.SortFunc(snapshots, func(a, b snapshotRef) int {
		at, _ := time.Parse(time.RFC3339Nano, a.Time)
		bt, _ := time.Parse(time.RFC3339Nano, b.Time)
		return at.Compare(bt)
	})
	id := snapshots[len(snapshots)-1].ID
	if err := w.step(ctx, job, "repository_check"); err != nil {
		return err
	}
	if err := r.restic(ctx, "check", "--read-data-subset=2.5%").Run(); err != nil {
		return failure("repository_check_failed", "The backup repository integrity check failed.")
	}
	if err := w.step(ctx, job, "sample_restore"); err != nil {
		return err
	}
	for _, name := range []string{"postgres.dump", "postgres.sha256", "inventory.tsv"} {
		path := filepath.Join(current, name)
		if err := r.restoreFile(ctx, id, path, path); err != nil {
			return err
		}
	}
	expected, err := os.ReadFile(filepath.Join(current, "postgres.sha256"))
	if err != nil {
		return err
	}
	dump := filepath.Join(current, "postgres.dump")
	actual, err := fileHash(dump)
	if err != nil || strings.TrimSpace(string(expected)) != actual ||
		childCommand(ctx, "pg_restore", "--file=/dev/null", dump).Run() != nil {
		return failure("dump_verification_failed", "The restored database archive failed verification.")
	}
	inventory, err := os.Open(filepath.Join(current, "inventory.tsv"))
	if err != nil {
		return err
	}
	defer inventory.Close()
	sample, err := sampleOriginals(inventory)
	if err != nil {
		return err
	}
	for _, a := range sample {
		path := filepath.Join(current, "sample")
		if err := r.restoreFile(ctx, id, a.source, path); err != nil {
			return err
		}
		info, statErr := os.Stat(path)
		actual, hashErr := fileHash(path)
		if statErr != nil || hashErr != nil || actual != a.hash || info.Size() != a.size {
			return failure("asset_verification_failed", "A restored original failed SHA-256 verification.")
		}
	}
	return nil
}

func sampleOriginals(inventory io.Reader) ([]asset, error) {
	const sampleSize = 5
	sample := make([]asset, 0, sampleSize)
	scanner := bufio.NewScanner(inventory)
	count := 0
	for scanner.Scan() {
		cols := strings.Split(scanner.Text(), "\t")
		if len(cols) != 5 || !hashPattern.MatchString(cols[2]) {
			return nil, failure("inventory_invalid", "The restored original inventory is invalid.")
		}
		if cols[4] == "-" {
			continue
		}
		size, err := strconv.ParseInt(cols[3], 10, 64)
		if err != nil {
			return nil, err
		}
		a := asset{hash: cols[2], size: size, source: cols[4]}
		count++
		if len(sample) < sampleSize {
			sample = append(sample, a)
		} else if i := rand.IntN(count); i < sampleSize {
			sample[i] = a
		}
	}
	return sample, scanner.Err()
}

func (r repository) restoreFile(ctx context.Context, id, source, target string) error {
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	cmd := r.restic(ctx, "dump", id, source)
	cmd.Stdout = file
	err = cmd.Run()
	closeErr := file.Close()
	if err != nil {
		return failure("sample_restore_failed", "Could not restore a file for verification.")
	}
	return closeErr
}

func fileHash(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
