package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	publishedTag = "family-photo-cloud-v2"
	pendingTag   = "family-photo-cloud-pending"
	repoName     = "family-photo-cloud"
)

type repository struct {
	name, work, password, rcloneConfig string
	timezone                           string
	limit                              int
	location                           *os.File
}

func (r repository) restic(ctx context.Context, args ...string) *exec.Cmd {
	cmd := childCommand(ctx, "restic", append([]string{"--repo", r.name, "--password-file", r.password,
		"--cache-dir", filepath.Join(r.work, "cache"), "--retry-lock", "30s"}, args...)...)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + r.work, "TMPDIR=" + r.work,
		"TZ=" + r.timezone,
		"RCLONE_CONFIG=" + r.rcloneConfig, "RCLONE_RETRIES=5", "RCLONE_LOW_LEVEL_RETRIES=10",
		"RCLONE_TRANSFERS=4", "RCLONE_CHECKERS=4",
	}
	if r.limit > 0 {
		cmd.Env = append(cmd.Env, "RCLONE_BWLIMIT="+strconv.Itoa(r.limit)+"k")
	}
	if r.location != nil {
		cmd.ExtraFiles = []*os.File{r.location}
	}
	return cmd
}

func childCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return cmd
}

func exitCode(err error, code int) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == code
}

type photoDrive struct {
	name, root, id string
}

func (w worker) photoDrives(ctx context.Context) (map[string]photoDrive, error) {
	drives := map[string]photoDrive{"main": {"main", w.cfg.MediaRoot, ""}}
	var exists bool
	if err := w.store.pool.QueryRow(ctx, `SELECT to_regclass('public.storage_volumes') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		return drives, err
	}
	rows, err := w.store.pool.Query(ctx, `SELECT name,volume_id::text FROM storage_volumes
	    WHERE name<>'main' AND state IN ('active','read_only','draining')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var drive photoDrive
		if err := rows.Scan(&drive.name, &drive.id); err != nil {
			return nil, err
		}
		if locationName.MatchString(drive.name) {
			drive.root = filepath.Join(w.cfg.VolumesRoot, drive.name)
			drives[drive.name] = drive
		}
	}
	return drives, rows.Err()
}

func (d photoDrive) available() bool {
	fi, err := os.Lstat(d.root)
	if err != nil || !fi.IsDir() {
		return false
	}
	if d.name == "main" {
		return true
	}
	root, err := os.OpenRoot(d.root)
	if err != nil {
		return false
	}
	defer root.Close()
	marker, err := root.Open(".family-photo-volume.json")
	if err != nil {
		return false
	}
	defer marker.Close()
	var value struct {
		ID   string `json:"volume_id"`
		Name string `json:"name"`
	}
	return json.NewDecoder(io.LimitReader(marker, 1024)).Decode(&value) == nil &&
		value.ID == d.id && value.Name == d.name
}

func (w worker) openLocation(name string) (*os.File, error) {
	if name != "" && !locationName.MatchString(name) {
		return nil, failure("folder_missing", "The backup folder is unavailable.")
	}
	fd, err := unix.Open(w.cfg.BackupRoot, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == nil && name != "" {
		root := fd
		fd, err = unix.Openat(root, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(root)
	}
	if err != nil {
		return nil, failure("folder_missing", "The backup folder is unavailable.")
	}
	return os.NewFile(uintptr(fd), name), nil
}

func (w worker) checkDisk(file *os.File, drives map[string]photoDrive) error {
	if w.cfg.AllowSameDisk {
		return nil
	}
	var destination unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &destination); err != nil {
		return failure("folder_missing", "The backup folder is unavailable.")
	}
	for _, drive := range drives {
		if !drive.available() {
			continue
		}
		var photo unix.Stat_t
		if err := unix.Stat(drive.root, &photo); err == nil && photo.Dev == destination.Dev {
			return failure("same_disk", "The backup folder is on a photo filesystem.")
		}
	}
	return nil
}

func locationSpace(file *os.File) (free, total int64) {
	var stats unix.Statfs_t
	if unix.Fstatfs(int(file.Fd()), &stats) == nil {
		return int64(stats.Bavail) * int64(stats.Bsize), int64(stats.Blocks) * int64(stats.Bsize)
	}
	return 0, 0
}

func (w worker) locations(ctx context.Context) ([]Location, error) {
	names := map[string]bool{"": false}
	folders, _ := os.ReadDir(w.cfg.BackupRoot)
	for _, folder := range folders {
		if folder.IsDir() && locationName.MatchString(folder.Name()) && folder.Name() != repoName {
			names[folder.Name()] = false
		}
	}
	rows, err := w.store.pool.Query(ctx, `SELECT location FROM backup_repositories WHERE destination='folder'`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		names[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	drives, err := w.photoDrives(ctx)
	if err != nil {
		return nil, err
	}
	locations := make([]Location, 0, len(names))
	for name, known := range names {
		loc := Location{Name: name, Known: known}
		file, err := w.openLocation(name)
		if err == nil {
			loc.FreeBytes, loc.TotalBytes = locationSpace(file)
			if known && !localConfigExists(file) {
				err = failure("folder_missing", "The registered backup repository is unavailable.")
			} else {
				err = w.checkDisk(file, drives)
			}
			file.Close()
		}
		loc.Problem = problemCode(err)
		locations = append(locations, loc)
	}
	return locations, nil
}

func localConfigExists(location *os.File) bool {
	fd, err := unix.Openat(int(location.Fd()), repoName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	var stat unix.Stat_t
	return unix.Fstatat(fd, "config", &stat, unix.AT_SYMLINK_NOFOLLOW) == nil && stat.Mode&unix.S_IFMT == unix.S_IFREG
}

func (w worker) openRepository(ctx context.Context, name string, target targetSettings, schedule Schedule, init bool) (repository, error) {
	r := repository{work: filepath.Join(w.cfg.WorkRoot, name), password: w.cfg.PasswordFile,
		rcloneConfig: w.cfg.RcloneConfig, timezone: w.cfg.Timezone.String()}
	ready := false
	defer func() {
		if !ready && r.location != nil {
			r.location.Close()
		}
	}()
	if name == "folder" {
		var err error
		r.location, err = w.openLocation(target.location)
		if err != nil {
			return repository{}, err
		}
		if target.known && !localConfigExists(r.location) {
			return repository{}, failure("folder_missing", "The registered backup repository is unavailable.")
		}
		if !target.known {
			var stat unix.Stat_t
			err := unix.Fstatat(int(r.location.Fd()), repoName, &stat, unix.AT_SYMLINK_NOFOLLOW)
			if !errors.Is(err, unix.ENOENT) && (err != nil || stat.Mode&unix.S_IFMT != unix.S_IFDIR || !localConfigExists(r.location)) {
				return repository{}, failure("repository_unavailable", "The backup repository path is already occupied.")
			}
		}
		drives, err := w.photoDrives(ctx)
		if err != nil {
			return repository{}, err
		}
		if err := w.checkDisk(r.location, drives); err != nil {
			return repository{}, err
		}
		r.name = "local:/proc/self/fd/3/" + repoName
	} else {
		r.name = "rclone:gdrive:" + repoName
		r.limit = schedule.UploadLimitKBps
		cmd := childCommand(ctx, "rclone", "--config", r.rcloneConfig, "listremotes")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + r.work}
		out, err := cmd.Output()
		if err != nil || !strings.Contains("\n"+string(out)+"\n", "\ngdrive:\n") {
			return repository{}, failure("google_config_missing", "Connect Google Drive on the host first.")
		}
	}
	if info, err := os.Stat(r.password); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return repository{}, failure("key_missing", "The backup password file is unavailable.")
	}
	if err := os.MkdirAll(r.work, 0o700); err != nil {
		return repository{}, failure("work_unavailable", "The backup work directory is unavailable.")
	}
	if ctx.Err() != nil {
		return repository{}, ctx.Err()
	}

	id, err := r.id(ctx)
	if exitCode(err, 10) {
		if target.known || target.repositoryID != nil {
			code := "repository_missing"
			if name == "folder" {
				code = "folder_missing"
			}
			return repository{}, failure(code, "The registered backup repository is unavailable.")
		}
		if !init {
			ready = true
			return r, nil
		}
		if name == "folder" {
			var stat unix.Stat_t
			if err := unix.Fstatat(int(r.location.Fd()), repoName, &stat, unix.AT_SYMLINK_NOFOLLOW); !errors.Is(err, unix.ENOENT) {
				return repository{}, failure("repository_unavailable", "The backup repository path is already occupied.")
			}
		}
		// Reserve the location before initialization so an unplugged disk
		// cannot be mistaken for a never-used destination after a crash.
		if _, err := w.store.pool.Exec(ctx, `INSERT INTO backup_repositories(destination,location) VALUES($1,$2)`, name, target.location); err != nil {
			return repository{}, err
		}
		if err := r.restic(ctx, "init").Run(); err != nil {
			return repository{}, failure("repository_init_failed", "Could not initialize the encrypted backup repository.")
		}
		id, err = r.id(ctx)
	}
	if err != nil {
		return repository{}, failure("repository_unavailable", "Could not open the encrypted backup repository.")
	}
	if target.repositoryID != nil && *target.repositoryID != id {
		code := "repository_changed"
		if name == "folder" {
			code = "folder_missing"
		}
		return repository{}, failure(code, "The backup repository does not match the registered repository.")
	}
	if init && target.repositoryID == nil {
		if _, err := w.store.pool.Exec(ctx, `INSERT INTO backup_repositories(destination,location,repository_id)
		    VALUES($1,$2,$3) ON CONFLICT (destination,location) DO UPDATE SET repository_id=EXCLUDED.repository_id
		    WHERE backup_repositories.repository_id IS NULL`, name, target.location, id); err != nil {
			return repository{}, err
		}
	}
	ready = true
	return r, nil
}

func (r repository) id(ctx context.Context) (string, error) {
	out, err := r.restic(ctx, "cat", "config").Output()
	if err != nil {
		return "", err
	}
	var config struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(out, &config); err != nil || !hashPattern.MatchString(config.ID) {
		return "", errors.New("invalid repository configuration")
	}
	return config.ID, nil
}

func (w worker) probe(ctx context.Context, name string, target targetSettings) error {
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	r, err := w.openRepository(probe, name, target, Schedule{}, false)
	if r.location != nil {
		defer r.location.Close()
	}
	if probe.Err() != nil {
		err = failure("repository_unavailable", "The backup repository did not respond in time.")
	}
	cancel()
	var free, used *int64
	if err == nil && r.location != nil {
		available, total := locationSpace(r.location)
		free, used = &available, new(int64)
		*used = total - available
	}
	if err == nil && name == "gdrive" {
		quota, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		cmd := childCommand(quota, "rclone", "--config", r.rcloneConfig, "about", "gdrive:", "--json")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + r.work}
		out, quotaErr := cmd.Output()
		if quotaErr == nil {
			var quota struct{ Free, Used *int64 }
			if json.Unmarshal(out, &quota) == nil {
				free, used = quota.Free, quota.Used
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_, err = w.store.pool.Exec(ctx, `UPDATE backup_destinations SET ready=$3,problem=$4,
	    free_bytes=$5,used_bytes=$6 WHERE name=$1 AND location=$2`, name, target.location, err == nil, problemCode(err), free, used)
	return err
}

type snapshotRef struct {
	ID   string `json:"id"`
	Time string `json:"time"`
}

func (r repository) snapshots(ctx context.Context, tag string) ([]snapshotRef, error) {
	out, err := r.restic(ctx, "snapshots", "--json", "--tag", tag).Output()
	if err != nil {
		return nil, err
	}
	var list []snapshotRef
	if err := json.NewDecoder(bytes.NewReader(out)).Decode(&list); err != nil {
		return nil, err
	}
	for _, item := range list {
		if !hashPattern.MatchString(item.ID) {
			return nil, fmt.Errorf("invalid snapshot identifier")
		}
	}
	return list, nil
}
