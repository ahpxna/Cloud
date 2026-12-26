// Package storage spreads original files over one or more drives.
//
// The main drive is the media root. It also keeps uploads in progress and
// previews. Every other drive is a folder below the volumes root that carries
// a marker file written when the owner added it, so an unplugged or swapped
// drive is noticed instead of being written to. A file has the same relative
// path (its storage key) on every drive.
package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Main is the name of the media root's drive.
const Main = "main"

const (
	markerFile   = ".family-photo-volume.json"
	releasedFile = ".family-photo-volume-released.json"
	incoming     = ".incoming"
	purging      = ".purging"
	originals    = "originals"
)

var (
	// ErrDriveOffline means the bytes may exist on a drive that is unplugged.
	ErrDriveOffline = errors.New("a photo drive is not connected")
	ErrUnknownDrive = errors.New("unknown drive")
	ErrInvalidKey   = errors.New("storage key leaves the drive")
	// ErrDriveInUse means photos are still on a drive about to be released.
	ErrDriveInUse = errors.New("the drive still holds photos")
)

// ValidName is what a drive's folder may be called.
var ValidName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}$`)

// State says what a drive is used for.
type State string

const (
	Active   State = "active"    // receives new photos
	ReadOnly State = "read_only" // keeps its photos, receives none
	Draining State = "draining"  // its photos are being moved away
	Removed  State = "removed"   // no longer used
)

// Problem explains why a drive cannot be used.
type Problem string

const (
	NotConnected Problem = "not_connected"
	OtherDrive   Problem = "other_drive"   // another drive is in its place
	NotWritable  Problem = "not_writable"  // mounted read-only or bad permissions
	NotADrive    Problem = "not_a_drive"   // a plain folder on the main disk
	InvalidName  Problem = "invalid_name"  // the folder name cannot be used
	KnownAs      Problem = "known_as"      // a known drive mounted under another name
	SameAsOther  Problem = "same_as_other" // the same disk as a drive already in use
)

// Row is a drive as the database knows it.
type Row struct {
	Name  string
	ID    string
	State State
}

// Usage is what the live originals on a drive add up to.
type Usage struct {
	Files int64
	Bytes int64
}

// Store keeps the list of drives.
type Store interface {
	Volumes(ctx context.Context) ([]Row, error)
	SaveVolume(ctx context.Context, row Row) error
	SetVolumeState(ctx context.Context, name string, state State) error
	ObserveVolume(ctx context.Context, name string, total, free int64) error
	VolumeUsage(ctx context.Context) (map[string]Usage, error)
}

// Volume is a drive's current condition.
type Volume struct {
	Name       string  `json:"name"`
	State      State   `json:"state"`
	Online     bool    `json:"online"`
	Problem    Problem `json:"problem,omitempty"`
	TotalBytes int64   `json:"total_bytes"`
	UsedBytes  int64   `json:"used_bytes"`
	FreeBytes  int64   `json:"free_bytes"`
	FloorBytes int64   `json:"floor_bytes"`
	Files      int64   `json:"files"`
	FileBytes  int64   `json:"file_bytes"`

	id   string
	root string
}

// Detected is a folder below the volumes root that is not in use yet.
type Detected struct {
	Name       string  `json:"name"`
	Problem    Problem `json:"problem,omitempty"`
	KnownAs    string  `json:"known_as,omitempty"`
	TotalBytes int64   `json:"total_bytes"`
	FreeBytes  int64   `json:"free_bytes"`
}

// Strategy is what "evenly" means.
type Strategy string

const (
	// ByPercent keeps every drive equally full, whatever its size.
	ByPercent Strategy = "percent"
	// ByBytes keeps the same amount of photos on every drive.
	ByBytes Strategy = "bytes"
)

// Policy is the owner's choice of how to spread files.
type Policy struct {
	Strategy Strategy
	// FloorBytes always stays free on the main drive. Other drives keep the
	// same amount free, but never more than a twentieth of their size.
	FloorBytes int64
}

type Config struct {
	MainRoot    string
	VolumesRoot string // empty: only the main drive
	Store       Store  // nil: only the main drive
	Policy      func() Policy
	// AllowSameDisk accepts plain folders as drives, for tests.
	AllowSameDisk bool
}

// Set is the drives in use. It is safe for concurrent use.
type Set struct {
	config Config

	refreshing sync.Mutex
	mu         sync.RWMutex
	volumes    map[string]*Volume
	detected   []Detected
}

type marker struct {
	VolumeID   string `json:"volume_id"`
	Name       string `json:"name"`
	ReleasedAt string `json:"released_at,omitempty"`
}

// Open prepares the main drive and looks for the others.
func Open(ctx context.Context, config Config) (*Set, error) {
	root, err := filepath.Abs(config.MainRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve media root: %w", err)
	}
	config.MainRoot = root
	if config.VolumesRoot != "" {
		if config.VolumesRoot, err = filepath.Abs(config.VolumesRoot); err != nil {
			return nil, fmt.Errorf("resolve volumes root: %w", err)
		}
	}
	if config.Policy == nil {
		config.Policy = func() Policy { return Policy{Strategy: ByPercent} }
	}
	set := &Set{config: config, volumes: map[string]*Volume{
		Main: {Name: Main, State: Active, Online: true, root: root},
	}}
	if err := prepare(root); err != nil {
		return nil, fmt.Errorf("prepare media root: %w", err)
	}
	if err := set.Refresh(ctx); err != nil {
		return nil, err
	}
	return set, nil
}

func prepare(root string) error {
	for _, folder := range []string{originals, purging} {
		if err := os.MkdirAll(filepath.Join(root, folder), 0o700); err != nil {
			return err
		}
	}
	return nil
}

// Refresh looks at every drive again.
func (s *Set) Refresh(ctx context.Context) error {
	s.refreshing.Lock()
	defer s.refreshing.Unlock()

	rows := []Row{{Name: Main, State: Active}}
	usage := map[string]Usage{}
	if s.config.Store != nil {
		var err error
		if rows, err = s.config.Store.Volumes(ctx); err != nil {
			return fmt.Errorf("list drives: %w", err)
		}
		if usage, err = s.config.Store.VolumeUsage(ctx); err != nil {
			return fmt.Errorf("measure drives: %w", err)
		}
	}
	policy := s.config.Policy()
	volumes := make(map[string]*Volume, len(rows))
	for _, row := range rows {
		if row.State == Removed {
			continue
		}
		volume := &Volume{Name: row.Name, State: row.State, id: row.ID, root: s.root(row.Name)}
		volume.Files, volume.FileBytes = usage[row.Name].Files, usage[row.Name].Bytes
		volume.Problem = s.check(volume)
		volume.Online = volume.Problem == ""
		if volume.Online {
			if err := measure(volume); err != nil {
				volume.Online, volume.Problem = false, NotConnected
			}
		}
		volume.FloorBytes = floor(volume, policy)
		if volume.Online && s.config.Store != nil {
			if err := s.config.Store.ObserveVolume(ctx, volume.Name, volume.TotalBytes, volume.FreeBytes); err != nil {
				return fmt.Errorf("record drive %s: %w", volume.Name, err)
			}
		}
		volumes[row.Name] = volume
	}
	detected := s.detect(volumes)
	s.mu.Lock()
	s.volumes, s.detected = volumes, detected
	s.mu.Unlock()
	return nil
}

func (s *Set) root(name string) string {
	if name == Main {
		return s.config.MainRoot
	}
	return filepath.Join(s.config.VolumesRoot, name)
}

// check reads a drive's marker. The main drive has none: the gateway's writer
// lease already pins it.
func (s *Set) check(volume *Volume) Problem {
	if volume.Name == Main {
		return ""
	}
	if s.config.VolumesRoot == "" {
		return NotConnected
	}
	found, err := readMarker(volume.root, markerFile)
	if err != nil {
		return NotConnected
	}
	if found.VolumeID != volume.id {
		return OtherDrive
	}
	return ""
}

func readMarker(root, name string) (marker, error) {
	var found marker
	contents, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		return found, err
	}
	if err := json.Unmarshal(contents, &found); err != nil {
		return found, fmt.Errorf("read drive marker: %w", err)
	}
	return found, nil
}

func measure(volume *Volume) error {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(volume.root, &stat); err != nil {
		return err
	}
	block := int64(stat.Bsize)
	volume.FreeBytes = int64(stat.Bavail) * block
	volume.UsedBytes = int64(stat.Blocks-stat.Bfree) * block
	volume.TotalBytes = volume.UsedBytes + volume.FreeBytes
	return nil
}

func floor(volume *Volume, policy Policy) int64 {
	if volume.Name == Main {
		return policy.FloorBytes
	}
	return min(policy.FloorBytes, volume.TotalBytes/20)
}

func device(path string) (uint64, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(stat.Dev), true
}

// detect lists folders the owner could add as drives.
func (s *Set) detect(known map[string]*Volume) []Detected {
	if s.config.VolumesRoot == "" {
		return nil
	}
	entries, err := os.ReadDir(s.config.VolumesRoot)
	if err != nil {
		return nil
	}
	names := map[string]string{}
	for _, volume := range known {
		if volume.id != "" {
			names[volume.id] = volume.Name
		}
	}
	var found []Detected
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(name, ".") || known[name] != nil {
			continue
		}
		item := Detected{Name: name}
		probe := &Volume{root: filepath.Join(s.config.VolumesRoot, name)}
		if err := measure(probe); err == nil {
			item.TotalBytes, item.FreeBytes = probe.TotalBytes, probe.FreeBytes
		}
		item.Problem = s.usable(name, probe.root, known)
		if existing, err := readMarker(probe.root, markerFile); err == nil && names[existing.VolumeID] != "" {
			item.Problem, item.KnownAs = KnownAs, names[existing.VolumeID]
		}
		found = append(found, item)
	}
	return found
}

// usable says why a folder cannot become a drive, or "".
func (s *Set) usable(name, root string, known map[string]*Volume) Problem {
	if !ValidName.MatchString(name) || name == Main {
		return InvalidName
	}
	if !s.config.AllowSameDisk {
		own, ok := device(root)
		if !ok {
			return NotConnected
		}
		for _, other := range []string{s.config.VolumesRoot, s.config.MainRoot} {
			if used, ok := device(other); ok && used == own {
				return NotADrive
			}
		}
		for _, volume := range known {
			if used, ok := device(volume.root); ok && volume.Online && used == own {
				return SameAsOther
			}
		}
	}
	probe, err := os.CreateTemp(root, ".family-photo-probe-")
	if err != nil {
		return NotWritable
	}
	probe.Close()
	_ = os.Remove(probe.Name())
	return ""
}

// Volumes lists the drives in use, the main drive first.
func (s *Set) Volumes() []Volume {
	s.mu.RLock()
	defer s.mu.RUnlock()
	list := make([]Volume, 0, len(s.volumes))
	for _, volume := range s.sorted() {
		list = append(list, *volume)
	}
	return list
}

// Detected lists folders that could be added as drives.
func (s *Set) Detected() []Detected {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]Detected{}, s.detected...)
}

func (s *Set) sorted() []*Volume {
	list := make([]*Volume, 0, len(s.volumes))
	for _, volume := range s.volumes {
		list = append(list, volume)
	}
	slices.SortFunc(list, func(a, b *Volume) int {
		switch {
		case a.Name == Main:
			return -1
		case b.Name == Main:
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return list
}

// Online names the drives that can be read now.
func (s *Set) Online() []string {
	var names []string
	for _, volume := range s.Volumes() {
		if volume.Online {
			names = append(names, volume.Name)
		}
	}
	return names
}

// FreeBytes is the room for new photos over every drive that takes them.
func (s *Set) FreeBytes() int64 {
	var free int64
	for _, volume := range s.Volumes() {
		if volume.Online && volume.State == Active {
			free += max(0, volume.FreeBytes-volume.FloorBytes)
		}
	}
	return free
}

func (s *Set) get(name string) (*Volume, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	volume, ok := s.volumes[name]
	if !ok {
		return nil, false
	}
	clone := *volume
	return &clone, true
}

// verify reads the drive's marker right now, so a drive unplugged since the
// last Refresh is not mistaken for the empty folder it was mounted on.
func (s *Set) verify(name string) (*Volume, error) {
	volume, ok := s.get(name)
	if !ok {
		return nil, ErrUnknownDrive
	}
	if !volume.Online {
		return nil, ErrDriveOffline
	}
	if problem := s.check(volume); problem != "" {
		s.markOffline(name, problem)
		return nil, ErrDriveOffline
	}
	return volume, nil
}

func (s *Set) markOffline(name string, problem Problem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if volume := s.volumes[name]; volume != nil {
		volume.Online, volume.Problem = false, problem
	}
}

func join(root, key string) (string, error) {
	if key == "" || filepath.IsAbs(key) || strings.ContainsRune(key, 0) {
		return "", ErrInvalidKey
	}
	path := filepath.Join(root, filepath.FromSlash(key))
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", ErrInvalidKey
	}
	return path, nil
}

// Path is where a file is or would be on a connected drive.
func (s *Set) Path(name, key string) (string, error) {
	volume, err := s.verify(name)
	if err != nil {
		return "", err
	}
	return join(volume.root, key)
}

// MainRoot is the media root.
func (s *Set) MainRoot() string { return s.config.MainRoot }

// Holding is the folder on a connected drive for files about to be deleted.
func (s *Set) Holding(name string) (string, error) {
	volume, err := s.verify(name)
	if err != nil {
		return "", err
	}
	return filepath.Join(volume.root, purging), nil
}

// Open opens a file on whichever drive has it.
func (s *Set) Open(key string) (*os.File, error) {
	var file *os.File
	err := s.find(key, func(_, path string) error {
		opened, err := os.Open(path)
		file = opened
		return err
	})
	return file, err
}

// Locate names the drive that has a file.
func (s *Set) Locate(key string) (string, error) {
	var found string
	err := s.find(key, func(name, path string) error {
		_, err := os.Stat(path)
		found = name
		return err
	})
	if err != nil {
		return "", err
	}
	return found, nil
}

// find tries the connected drives in turn. A file being moved is on its new
// drive before it leaves the old one, so a second round cannot miss it.
func (s *Set) find(key string, try func(name, path string) error) error {
	if _, err := join(s.config.MainRoot, key); err != nil {
		return err
	}
	var failure error
	for range 2 {
		for _, volume := range s.Volumes() {
			if !volume.Online {
				continue
			}
			path, err := join(volume.root, key)
			if err != nil {
				return err
			}
			err = try(volume.Name, path)
			if err == nil {
				return nil
			}
			if !errors.Is(err, fs.ErrNotExist) {
				failure = err
			}
		}
	}
	for _, volume := range s.Volumes() {
		if _, err := s.verify(volume.Name); err != nil {
			return ErrDriveOffline
		}
	}
	if failure != nil {
		return failure
	}
	return fs.ErrNotExist
}

// ---------------------------------------------------------------- spreading

// load is how full a drive counts as, from 0 to 1, and what one byte adds.
func load(volume *Volume, strategy Strategy, allBytes int64) (float64, float64) {
	if strategy == ByBytes {
		weight := 1 / float64(max(1, allBytes))
		return float64(volume.FileBytes) * weight, weight
	}
	weight := 1 / float64(max(1, volume.TotalBytes))
	return float64(volume.UsedBytes) * weight, weight
}

// room is how many bytes a drive can still take.
func room(volume *Volume) int64 { return volume.FreeBytes - volume.FloorBytes }

func (s *Set) allBytes() int64 {
	var total int64
	for _, volume := range s.volumes {
		total += volume.FileBytes
	}
	return total
}

// Place chooses the drive for a new original: the least full one with room.
// The bytes are already on the main drive, so that is always possible.
func (s *Set) Place(size int64) string {
	strategy := s.config.Policy().Strategy
	s.mu.Lock()
	defer s.mu.Unlock()
	best, bestLoad := Main, math.Inf(1)
	for _, volume := range s.sorted() {
		if !volume.Online || volume.State != Active {
			continue
		}
		needed := size
		if volume.Name == Main {
			needed = 0
		}
		if room(volume) < needed {
			continue
		}
		if value, _ := load(volume, strategy, s.allBytes()); value < bestLoad {
			best, bestLoad = volume.Name, value
		}
	}
	return best
}

// Stored keeps the numbers right between two looks at the drives.
func (s *Set) Stored(name string, bytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	volume := s.volumes[name]
	if volume == nil {
		return
	}
	volume.FreeBytes -= bytes
	volume.UsedBytes += bytes
	volume.FileBytes += bytes
	if bytes > 0 {
		volume.Files++
	} else {
		volume.Files--
	}
}

// Plan is the next useful move.
type Plan struct {
	From, To string
	// MaxBytes is the largest file that helps without overshooting.
	MaxBytes int64
	Draining bool
}

// Plan finds a move that empties a draining drive or, when balance is true,
// evens out drives whose load differs by more than threshold percent. Drives
// in skip have no file left that could be moved.
func (s *Set) Plan(balance bool, threshold float64, skip map[string]bool) (Plan, bool) {
	strategy := s.config.Policy().Strategy
	s.mu.RLock()
	defer s.mu.RUnlock()
	all := s.allBytes()
	type candidate struct {
		volume       *Volume
		load, weight float64
	}
	var active []candidate
	for _, volume := range s.sorted() {
		if volume.Online && volume.State == Active {
			value, weight := load(volume, strategy, all)
			active = append(active, candidate{volume, value, weight})
		}
	}
	slices.SortStableFunc(active, func(a, b candidate) int {
		switch {
		case a.load < b.load:
			return -1
		case a.load > b.load:
			return 1
		}
		return 0
	})
	for _, volume := range s.sorted() {
		if !volume.Online || volume.State != Draining || volume.Files <= 0 || skip[volume.Name] {
			continue
		}
		for _, target := range active {
			if available := room(target.volume); available > 0 {
				return Plan{From: volume.Name, To: target.volume.Name, MaxBytes: available, Draining: true}, true
			}
		}
	}
	if !balance {
		return Plan{}, false
	}
	for index := len(active) - 1; index > 0; index-- {
		from := active[index]
		if from.volume.Files <= 0 || skip[from.volume.Name] {
			continue
		}
		for _, to := range active[:index] {
			gap := from.load - to.load
			if gap*100 <= threshold {
				break
			}
			limit := min(int64(gap/(from.weight+to.weight)), room(to.volume))
			if limit > 0 {
				return Plan{From: from.volume.Name, To: to.volume.Name, MaxBytes: limit}, true
			}
		}
	}
	return Plan{}, false
}

// Spread is the difference in percent between the fullest and the emptiest
// drive that takes new photos.
func (s *Set) Spread() float64 {
	strategy := s.config.Policy().Strategy
	s.mu.RLock()
	defer s.mu.RUnlock()
	low, high := math.Inf(1), math.Inf(-1)
	for _, volume := range s.volumes {
		if volume.Online && volume.State == Active {
			value, _ := load(volume, strategy, s.allBytes())
			low, high = min(low, value), max(high, value)
		}
	}
	if high <= low {
		return 0
	}
	return (high - low) * 100
}

// ------------------------------------------------------------ adding/removing

// Adopt starts using a connected drive.
func (s *Set) Adopt(ctx context.Context, name, newID string) error {
	if s.config.Store == nil || s.config.VolumesRoot == "" {
		return ErrUnknownDrive
	}
	if err := s.Refresh(ctx); err != nil {
		return err
	}
	detected := s.Detected()
	index := slices.IndexFunc(detected, func(item Detected) bool { return item.Name == name })
	if index < 0 {
		return ErrUnknownDrive
	}
	if problem := detected[index].Problem; problem != "" {
		return &ProblemError{Problem: problem}
	}
	name = detected[index].Name // as the folder is called, not as it was asked for
	root := s.root(name)
	id := newID
	// A drive from an earlier installation keeps its identity.
	if existing, err := readMarker(root, markerFile); err == nil && existing.VolumeID != "" {
		id = existing.VolumeID
	}
	if err := prepare(root); err != nil {
		return &ProblemError{Problem: NotWritable}
	}
	if err := os.MkdirAll(filepath.Join(root, incoming), 0o700); err != nil {
		return &ProblemError{Problem: NotWritable}
	}
	if err := writeMarker(root, markerFile, marker{VolumeID: id, Name: name}); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(root, releasedFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := syncFolder(root); err != nil {
		return err
	}
	if err := s.config.Store.SaveVolume(ctx, Row{Name: name, ID: id, State: Active}); err != nil {
		return err
	}
	return s.Refresh(ctx)
}

// ProblemError says why a drive cannot be added.
type ProblemError struct{ Problem Problem }

func (e *ProblemError) Error() string { return "drive cannot be used: " + string(e.Problem) }

func writeMarker(root, name string, value marker) error {
	contents, err := json.Marshal(value)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(root, ".family-photo-marker-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(append(contents, '\n'))
	if err == nil {
		err = file.Chmod(0o644)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(file.Name(), filepath.Join(root, name))
	}
	if err == nil {
		err = syncFolder(root)
	}
	return err
}

// SetState changes what a drive is used for.
func (s *Set) SetState(ctx context.Context, name string, state State) error {
	if _, ok := s.get(name); !ok || s.config.Store == nil {
		return ErrUnknownDrive
	}
	if state != Active && state != ReadOnly && state != Draining {
		return errors.New("invalid drive state")
	}
	if err := s.config.Store.SetVolumeState(ctx, name, state); err != nil {
		return err
	}
	return s.Refresh(ctx)
}

// Release stops using an emptied drive and leaves the note on it that the
// host script checks before unmounting. The database refuses while a live
// photo or an unfinished move still refers to the drive.
func (s *Set) Release(ctx context.Context, name string) error {
	if name == Main || s.config.Store == nil {
		return ErrUnknownDrive
	}
	volume, err := s.verify(name)
	if err != nil {
		return err
	}
	if volume.State != Draining {
		return ErrDriveInUse
	}
	if left, err := filesLeft(volume.root); err != nil {
		return err
	} else if left > 0 {
		return ErrDriveInUse
	}
	if err := s.config.Store.SetVolumeState(ctx, name, Removed); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.volumes, name)
	s.mu.Unlock()
	note := marker{VolumeID: volume.id, Name: name, ReleasedAt: time.Now().UTC().Format(time.RFC3339)}
	if err := writeMarker(volume.root, releasedFile, note); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(volume.root, markerFile)); err != nil {
		return err
	}
	if err := syncFolder(volume.root); err != nil {
		return err
	}
	return s.Refresh(ctx)
}

func filesLeft(root string) (int, error) {
	count := 0
	for _, folder := range []string{originals, incoming, purging} {
		err := filepath.WalkDir(filepath.Join(root, folder), func(_ string, entry fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err == nil && !entry.IsDir() {
				count++
			}
			return err
		})
		if err != nil {
			return 0, err
		}
	}
	return count, nil
}

// Forget drops an unplugged drive that holds no photos.
func (s *Set) Forget(ctx context.Context, name string) error {
	volume, ok := s.get(name)
	if !ok || name == Main || s.config.Store == nil {
		return ErrUnknownDrive
	}
	if volume.Online {
		return ErrDriveInUse
	}
	if err := s.config.Store.SetVolumeState(ctx, name, Removed); err != nil {
		return err
	}
	return s.Refresh(ctx)
}

// Folder is the root of a drive for a process that only reads. It fails with
// ErrDriveOffline when the drive is not connected.
func Folder(mainRoot, volumesRoot, name string) (string, error) {
	if name == Main {
		return mainRoot, nil
	}
	root := filepath.Join(volumesRoot, name)
	if found, err := readMarker(root, markerFile); err != nil || found.VolumeID == "" {
		return "", ErrDriveOffline
	}
	return root, nil
}
