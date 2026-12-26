package upload

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"family-photo-cloud/internal/storage"
	"family-photo-cloud/internal/vault"
)

var safeID = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

type Processor struct {
	repository Repository
	mediaRoot  string
	volumes    *storage.Set
	mediaKey   *vault.Key
	// content serializes uploads, moves and purges by storage key. The writer
	// lease guarantees a single gateway process.
	content keyedMutex
}

// keyedMutex hands out one mutex per key and forgets keys nobody holds.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedLock
}

type keyedLock struct {
	mu    sync.Mutex
	users int
}

func (k *keyedMutex) lock(key string) func() {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[string]*keyedLock)
	}
	entry := k.locks[key]
	if entry == nil {
		entry = &keyedLock{}
		k.locks[key] = entry
	}
	entry.users++
	k.mu.Unlock()
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		k.mu.Lock()
		entry.users--
		if entry.users == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}

// CompletedTusUpload is reconstructed from tusd's durable FileInfo sidecar.
// It closes the crash window between tusd acknowledging the final PATCH and
// the gateway consuming its in-memory CompleteUploads notification.
type CompletedTusUpload struct {
	ID     string
	Offset int64
}

// tusFileInfo is the subset of tusd's sidecar the gateway trusts. tusd's
// filestore writes the sidecar once at creation and never rewrites its Offset:
// the durable offset is the payload file size, exactly as filestore.GetUpload
// derives it. The sidecar Offset field is therefore deliberately not read.
type tusFileInfo struct {
	ID   string `json:"ID"`
	Size int64  `json:"Size"`
}

// TusResourceState is derived only from tusd's durable payload and sidecar.
// It is intentionally independent of the database state so expiry/restart can
// reconcile the final PATCH crash window before deleting any bytes.
type TusResourceState int

const (
	TusAbsent TusResourceState = iota
	TusIncomplete
	TusComplete
	TusInconsistent
)

type TusResourceInspection struct {
	State  TusResourceState
	Offset int64
	Size   int64
}

// NewProcessor keeps every original on the main drive.
func NewProcessor(repository Repository, mediaRoot string, mediaKey *vault.Key) (*Processor, error) {
	volumes, err := storage.Open(context.Background(), storage.Config{MainRoot: mediaRoot})
	if err != nil {
		return nil, err
	}
	return NewVolumeProcessor(repository, volumes, mediaKey)
}

// NewVolumeProcessor spreads originals over the drives in volumes.
func NewVolumeProcessor(repository Repository, volumes *storage.Set, mediaKey *vault.Key) (*Processor, error) {
	if mediaKey == nil {
		return nil, errors.New("media encryption key is required")
	}
	absolute := volumes.MainRoot()
	for _, directory := range []string{
		filepath.Join(absolute, ".staging", "tus"),
		filepath.Join(absolute, ".quarantine"),
	} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return nil, fmt.Errorf("create media directory: %w", err)
		}
	}
	return &Processor{repository: repository, mediaRoot: absolute, volumes: volumes, mediaKey: mediaKey}, nil
}

func (p *Processor) StagingDirectory() string {
	return filepath.Join(p.mediaRoot, ".staging", "tus")
}

func (p *Processor) InspectTusResource(id string, expectedSize int64) (TusResourceInspection, error) {
	if !safeID.MatchString(id) || expectedSize < 0 {
		return TusResourceInspection{State: TusInconsistent}, ErrUploadResourceInconsistent
	}
	payloadPath := filepath.Join(p.StagingDirectory(), id)
	infoPath := payloadPath + ".info"
	payloadStat, payloadErr := os.Stat(payloadPath)
	infoStat, infoErr := os.Stat(infoPath)
	payloadMissing := errors.Is(payloadErr, os.ErrNotExist)
	infoMissing := errors.Is(infoErr, os.ErrNotExist)
	if payloadErr != nil && !payloadMissing {
		return TusResourceInspection{}, fmt.Errorf("stat tus payload: %w", payloadErr)
	}
	if infoErr != nil && !infoMissing {
		return TusResourceInspection{}, fmt.Errorf("stat tus sidecar: %w", infoErr)
	}
	if payloadMissing && infoMissing {
		return TusResourceInspection{State: TusAbsent}, nil
	}
	if payloadMissing || infoMissing || !payloadStat.Mode().IsRegular() || !infoStat.Mode().IsRegular() {
		return TusResourceInspection{State: TusInconsistent}, nil
	}

	contents, err := os.ReadFile(infoPath)
	if err != nil {
		return TusResourceInspection{}, fmt.Errorf("read tus sidecar: %w", err)
	}
	var info tusFileInfo
	if err := json.Unmarshal(contents, &info); err != nil {
		return TusResourceInspection{State: TusInconsistent}, nil
	}
	inspection := TusResourceInspection{Offset: payloadStat.Size(), Size: info.Size}
	if info.ID != id || info.Size != expectedSize || info.Size < 0 || inspection.Offset > info.Size {
		inspection.State = TusInconsistent
		return inspection, nil
	}
	if inspection.Offset == info.Size {
		inspection.State = TusComplete
		return inspection, nil
	}
	inspection.State = TusIncomplete
	return inspection, nil
}

func (p *Processor) CompletedTusUploads() ([]CompletedTusUpload, error) {
	entries, err := os.ReadDir(p.StagingDirectory())
	if err != nil {
		return nil, fmt.Errorf("read tus staging directory: %w", err)
	}
	completed := make([]CompletedTusUpload, 0)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".info") {
			continue
		}
		contents, err := os.ReadFile(filepath.Join(p.StagingDirectory(), entry.Name()))
		if err != nil {
			p.quarantineBadSidecar(entry.Name())
			continue
		}
		var info tusFileInfo
		if err := json.Unmarshal(contents, &info); err != nil {
			p.quarantineBadSidecar(entry.Name())
			continue
		}
		if !safeID.MatchString(info.ID) || info.ID+".info" != entry.Name() || info.Size <= 0 {
			continue
		}
		stat, err := os.Stat(filepath.Join(p.StagingDirectory(), info.ID))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("stat completed tus object %q: %w", info.ID, err)
		}
		if !stat.Mode().IsRegular() || stat.Size() != info.Size {
			continue
		}
		completed = append(completed, CompletedTusUpload{ID: info.ID, Offset: stat.Size()})
	}
	return completed, nil
}

func (p *Processor) quarantineBadSidecar(name string) {
	source := filepath.Join(p.StagingDirectory(), name)
	destination := filepath.Join(p.mediaRoot, ".quarantine", name+".bad-info")
	if _, err := os.Stat(destination); err == nil {
		return
	}
	if err := os.Rename(source, destination); err == nil {
		_ = syncDirectory(filepath.Dir(destination))
	}
}

func (p *Processor) Process(ctx context.Context, id string) error {
	session, err := p.repository.BeginVerification(ctx, id)
	if err != nil {
		return err
	}
	if session.State == StateAvailable {
		return nil
	}
	if !safeID.MatchString(session.ID) || !safeID.MatchString(session.OwnerID) {
		return p.fail(ctx, session.ID, "unsafe_storage_identifier", errors.New("unsafe storage identifier"))
	}
	storageKey, err := p.finalStorageKey(session)
	if err != nil {
		return p.fail(ctx, session.ID, "unsafe_storage_identifier", err)
	}
	if session.State == StateCommitting && session.FinalStorageKey != "" && session.FinalStorageKey != storageKey {
		return fmt.Errorf("published storage key does not match upload: %w", vault.ErrWrongKey)
	}
	unlock := p.content.lock(storageKey)
	defer unlock()

	stagePath := filepath.Join(p.StagingDirectory(), session.ID)
	// An identical file may already be on some drive.
	volume, finalErr := p.volumes.Locate(storageKey)
	target := ""
	var original storage.StoredOriginal
	if finalErr == nil {
		original, finalErr = p.volumes.VerifyOriginal(ctx, volume, storageKey, session.OwnerID, p.mediaKey, session.ClientSHA256, session.ExpectedSize)
		if finalErr != nil {
			finalErr = fmt.Errorf("verify published original: %w", finalErr)
			if volume == storage.Main || !errors.Is(finalErr, storage.ErrDamaged) {
				return finalErr
			}
			target = storage.Main
		}
	} else if !errors.Is(finalErr, os.ErrNotExist) && !errors.Is(finalErr, storage.ErrDriveOffline) {
		return finalErr
	}
	stored := finalErr == nil

	observedHash := session.ClientSHA256
	if _, statErr := os.Stat(stagePath); statErr == nil {
		var observedSize int64
		observedHash, observedSize, err = hashAndSync(ctx, stagePath)
		if err != nil {
			return p.fail(ctx, session.ID, "content_read_failed", err)
		}
		if observedSize != session.ExpectedSize || observedHash != session.ClientSHA256 {
			return p.quarantine(ctx, session, stagePath, observedHash, observedSize)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return p.fail(ctx, session.ID, "staging_stat_failed", statErr)
	} else if !stored {
		if !errors.Is(finalErr, os.ErrNotExist) {
			return finalErr
		}
		return p.recoverQuarantine(ctx, session)
	}

	if session.State == StateVerifying {
		if err := p.repository.MarkVerified(ctx, session.ID, observedHash); err != nil {
			return err
		}
	}
	if err := p.repository.MarkCommitting(ctx, session.ID, storageKey); err != nil {
		return err
	}

	if !stored {
		volume, original, err = p.volumes.CommitOriginal(ctx, target, stagePath, storageKey, session.OwnerID, p.mediaKey, observedHash, session.ExpectedSize)
		if err != nil {
			// Stay COMMITTING. Reconciliation can safely retry because an
			// existing original is never replaced.
			return fmt.Errorf("durable_commit_move_failed: %w", err)
		}
	}
	if err := p.repository.MarkAvailable(ctx, session.ID, storageKey, volume, observedHash, original.SHA256, original.Size); err != nil {
		return err
	}
	if !stored {
		p.volumes.Stored(volume, original.Size)
	}

	// The TUS sidecar is no longer authoritative after the database commit.
	// Removing it only after MarkAvailable preserves crash recovery.
	return p.removeStaged(session.ID)
}

// removeStaged deletes an upload's bytes from the staging folder, the sidecar
// last: a crash in between leaves something CompletedTusUploads can find.
func (p *Processor) removeStaged(id string) error {
	path := filepath.Join(p.StagingDirectory(), id)
	for _, name := range []string{path, path + ".info"} {
		if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove completed upload: %w", err)
		}
	}
	_ = syncDirectory(p.StagingDirectory())
	return nil
}

func (p *Processor) quarantine(ctx context.Context, session Session, path string, hash [32]byte, size int64) error {
	if session.State != StateQuarantining {
		if err := p.repository.MarkQuarantineIntent(ctx, session.ID, hash, "sha256_or_size_mismatch"); err != nil {
			return err
		}
	}
	destination := filepath.Join(p.mediaRoot, ".quarantine", session.ID+"."+hex.EncodeToString(hash[:8])+".bad")
	if err := quarantineWithoutReplace(ctx, path, destination, hash, size); err != nil {
		return fmt.Errorf("quarantine_move_failed: %w", err)
	}
	if err := syncDirectory(filepath.Dir(destination)); err != nil {
		return fmt.Errorf("quarantine_sync_failed: %w", err)
	}
	if err := p.repository.MarkQuarantined(ctx, session.ID, hash, "sha256_or_size_mismatch"); err != nil {
		return err
	}
	return ErrChecksumMismatch
}

func (p *Processor) recoverQuarantine(ctx context.Context, session Session) error {
	matches, err := filepath.Glob(filepath.Join(p.mediaRoot, ".quarantine", session.ID+".*.bad"))
	if err != nil || len(matches) != 1 {
		if err == nil {
			err = errors.New("staging, destination, and unique quarantine object are missing")
		}
		if session.State == StateQuarantining {
			return fmt.Errorf("quarantine_recovery_missing: %w", err)
		}
		return p.fail(ctx, session.ID, "content_missing", err)
	}
	hash, size, err := hashAndSync(ctx, matches[0])
	if err != nil {
		return fmt.Errorf("quarantine_read_failed: %w", err)
	}
	if size == session.ExpectedSize && bytes.Equal(hash[:], session.ClientSHA256[:]) {
		return fmt.Errorf("unexpected_valid_quarantine: %w", ErrInvalidState)
	}
	if session.State != StateQuarantining {
		if err := p.repository.MarkQuarantineIntent(ctx, session.ID, hash, "sha256_or_size_mismatch"); err != nil {
			return err
		}
	}
	if err := p.repository.MarkQuarantined(ctx, session.ID, hash, "sha256_or_size_mismatch"); err != nil {
		return err
	}
	return ErrChecksumMismatch
}

func (p *Processor) fail(ctx context.Context, id, code string, cause error) error {
	if err := p.repository.MarkFailed(ctx, id, code); err != nil {
		return fmt.Errorf("%s: %v (record failure: %w)", code, cause, err)
	}
	return fmt.Errorf("%s: %w", code, cause)
}

func (p *Processor) finalStorageKey(session Session) (string, error) {
	name, err := p.mediaKey.Name(session.OwnerID, session.ClientSHA256)
	if err != nil {
		return "", err
	}
	return "originals/" + session.OwnerID + "/" + name[:2] + "/" + name, nil
}

// Expire deletes only a durably incomplete TUS resource. A complete final
// PATCH wins over stale database expiry state; inconsistent metadata is
// preserved for operator/reconciliation inspection rather than destroyed.
func (p *Processor) Expire(ctx context.Context, session Session) error {
	inspection, err := p.InspectTusResource(session.ID, session.ExpectedSize)
	if err != nil {
		return err
	}
	switch inspection.State {
	case TusComplete:
		if err := p.repository.MarkReceived(ctx, session.ID, inspection.Offset); err != nil {
			if errors.Is(err, ErrInvalidState) {
				current, loadErr := p.repository.SessionByID(ctx, session.ID)
				if loadErr == nil && current.State != StateCreated && current.State != StateUploading && current.State != StateFailed {
					return nil
				}
			}
			return err
		}
		return nil
	case TusInconsistent:
		return ErrUploadResourceInconsistent
	case TusAbsent, TusIncomplete:
		if session.ReceivedSize >= session.ExpectedSize {
			return ErrUploadResourceInconsistent
		}
		// Safe to remove below.
	default:
		return ErrUploadResourceInconsistent
	}
	for _, path := range []string{
		filepath.Join(p.StagingDirectory(), session.ID),
		filepath.Join(p.StagingDirectory(), session.ID+".info"),
	} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove expired staging data: %w", err)
		}
	}
	if err := syncDirectory(p.StagingDirectory()); err != nil {
		return fmt.Errorf("sync expired staging cleanup: %w", err)
	}
	return p.repository.MarkExpired(ctx, session.ID)
}

// ResetForRetry is used only when an authenticated device has lost its local
// TUS resume context. The durable TUS resource is inspected before the database
// is reset, so a complete final PATCH can never be deleted by a stale client.
func (p *Processor) ResetForRetry(ctx context.Context, id, ownerID string) (Session, error) {
	session, err := p.repository.SessionByID(ctx, id)
	if err != nil {
		return Session{}, err
	}
	if session.OwnerID != ownerID {
		return Session{}, ErrOwnerMismatch
	}
	if session.State != StateCreated && session.State != StateUploading {
		return Session{}, ErrInvalidState
	}
	inspection, err := p.InspectTusResource(session.ID, session.ExpectedSize)
	if err != nil {
		return Session{}, err
	}
	switch inspection.State {
	case TusComplete:
		if session.State != StateUploading {
			return Session{}, ErrUploadResourceInconsistent
		}
		if err := p.repository.MarkReceived(ctx, session.ID, inspection.Offset); err != nil {
			return Session{}, err
		}
		return p.repository.SessionByID(ctx, session.ID)
	case TusInconsistent:
		return Session{}, ErrUploadResourceInconsistent
	case TusAbsent, TusIncomplete:
		// A database offset claiming the complete object is authoritative enough
		// to prevent destructive reset, even when the TUS sidecar/payload no
		// longer agrees. Preserve the evidence for reconciliation instead.
		if session.ReceivedSize >= session.ExpectedSize {
			return Session{}, ErrUploadResourceInconsistent
		}
		// Safe to reset below.
	default:
		return Session{}, ErrUploadResourceInconsistent
	}

	reset, err := p.repository.ResetForRetry(ctx, id, ownerID)
	if err != nil {
		return Session{}, err
	}
	for _, path := range []string{
		filepath.Join(p.StagingDirectory(), reset.ID),
		filepath.Join(p.StagingDirectory(), reset.ID+".info"),
	} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return Session{}, fmt.Errorf("remove reset staging data: %w", err)
		}
	}
	if err := syncDirectory(p.StagingDirectory()); err != nil {
		return Session{}, fmt.Errorf("sync reset staging cleanup: %w", err)
	}
	return reset, nil
}

func hashAndSync(ctx context.Context, path string) ([32]byte, int64, error) {
	file, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return [32]byte{}, 0, err
	}
	defer file.Close()
	hasher := sha256.New()
	buffer := make([]byte, 1<<20)
	var size int64
	for {
		if err := ctx.Err(); err != nil {
			return [32]byte{}, size, err
		}
		read, err := file.Read(buffer)
		if read > 0 {
			if _, writeErr := hasher.Write(buffer[:read]); writeErr != nil {
				return [32]byte{}, size, writeErr
			}
			size += int64(read)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return [32]byte{}, size, err
		}
	}
	if err := file.Sync(); err != nil {
		return [32]byte{}, size, err
	}
	var result [32]byte
	copy(result[:], hasher.Sum(nil))
	return result, size, nil
}

func quarantineWithoutReplace(ctx context.Context, source, destination string, expectedHash [32]byte, expectedSize int64) error {
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	sourceStat, sourceErr := os.Stat(source)
	destinationStat, destinationErr := os.Stat(destination)
	sourceExists := sourceErr == nil
	destinationExists := destinationErr == nil
	if sourceErr != nil && !errors.Is(sourceErr, os.ErrNotExist) {
		return sourceErr
	}
	if destinationErr != nil && !errors.Is(destinationErr, os.ErrNotExist) {
		return destinationErr
	}
	if !sourceExists && !destinationExists {
		return errors.New("quarantine source and destination are both absent")
	}
	verifyDestination := func() error {
		hash, size, err := hashAndSync(ctx, destination)
		if err != nil {
			return err
		}
		if size != expectedSize || !bytes.Equal(hash[:], expectedHash[:]) {
			return errors.New("existing quarantine destination failed integrity verification")
		}
		return nil
	}
	if destinationExists {
		if !destinationStat.Mode().IsRegular() {
			return errors.New("quarantine destination is not a regular file")
		}
		if err := verifyDestination(); err != nil {
			return err
		}
		if sourceExists {
			if !sourceStat.Mode().IsRegular() {
				return errors.New("quarantine source is not a regular file")
			}
			hash, size, err := hashAndSync(ctx, source)
			if err != nil {
				return err
			}
			if size != expectedSize || !bytes.Equal(hash[:], expectedHash[:]) {
				return errors.New("quarantine source changed after intent")
			}
			if err := os.Remove(source); err != nil {
				return err
			}
			return syncDirectory(filepath.Dir(source))
		}
		return nil
	}
	if !sourceStat.Mode().IsRegular() {
		return errors.New("quarantine source is not a regular file")
	}
	if err := os.Rename(source, destination); err != nil {
		return err
	}
	if err := syncDirectory(filepath.Dir(destination)); err != nil {
		return err
	}
	return verifyDestination()
}

func syncDirectory(directory string) error {
	handle, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer handle.Close()
	return handle.Sync()
}

// Cancel stops an unfinished upload at its owner's request: the partial bytes
// are deleted and the session is marked cancelled. The caller holds the
// upload's tusd lock, so no request is writing it. An upload whose bytes all
// arrived is recorded as received instead and ErrAlreadyReceived returned.
func (p *Processor) Cancel(ctx context.Context, id, ownerID string) error {
	session, err := p.repository.SessionByID(ctx, id)
	if err != nil {
		return err
	}
	if session.OwnerID != ownerID {
		return ErrNotFound
	}
	switch session.State {
	case StateExpired:
		return nil
	case StateCreated, StateUploading, StateFailed:
	case StateQuarantining, StateQuarantined:
		return ErrInvalidState
	default:
		return ErrAlreadyReceived
	}
	inspection, err := p.InspectTusResource(session.ID, session.ExpectedSize)
	if err != nil {
		return err
	}
	switch inspection.State {
	case TusComplete:
		if session.State == StateUploading {
			if err := p.repository.MarkReceived(ctx, session.ID, inspection.Offset); err != nil {
				return err
			}
			return ErrAlreadyReceived
		}
	case TusInconsistent:
		return ErrUploadResourceInconsistent
	}
	for _, path := range []string{
		filepath.Join(p.StagingDirectory(), session.ID),
		filepath.Join(p.StagingDirectory(), session.ID+".info"),
	} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove cancelled staging data: %w", err)
		}
	}
	if err := syncDirectory(p.StagingDirectory()); err != nil {
		return fmt.Errorf("sync cancelled staging cleanup: %w", err)
	}
	return p.repository.MarkCancelled(ctx, session.ID, ownerID)
}

// VerifyAgain queues an upload that failed after all its bytes arrived. The
// caller holds the upload's tusd lock.
func (p *Processor) VerifyAgain(ctx context.Context, id string) error {
	queue, ok := p.repository.(interface {
		RequeueFailed(ctx context.Context, id string) error
	})
	if !ok {
		return ErrInvalidState
	}
	session, err := p.repository.SessionByID(ctx, id)
	if err != nil {
		return err
	}
	if session.State != StateFailed {
		return ErrInvalidState
	}
	inspection, err := p.InspectTusResource(id, session.ExpectedSize)
	if err != nil {
		return err
	}
	if inspection.State != TusComplete {
		return ErrUploadResourceInconsistent
	}
	return queue.RequeueFailed(ctx, id)
}

// Discard is Cancel on behalf of the owner of the upload.
func (p *Processor) Discard(ctx context.Context, id string) error {
	session, err := p.repository.SessionByID(ctx, id)
	if err != nil {
		return err
	}
	return p.Cancel(ctx, id, session.OwnerID)
}

// StagedBytes opens the bytes received so far for an upload (for previews).
func (p *Processor) StagedBytes(id string) (*os.File, int64, error) {
	if !safeID.MatchString(id) {
		return nil, 0, ErrNotFound
	}
	file, err := os.Open(filepath.Join(p.StagingDirectory(), id))
	if err != nil {
		return nil, 0, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, 0, ErrNotFound
	}
	return file, info.Size(), nil
}

// PurgeStore is the database side of permanent deletion.
type PurgeStore interface {
	PurgeCandidate(ctx context.Context, ownerID, assetID string, trashedBefore *time.Time) (PurgeCandidate, error)
	// ExpiredTrash lists only assets on the named drives.
	ExpiredTrash(ctx context.Context, cutoff time.Time, drives []string, limit int) ([]PurgeCandidate, error)
	PurgeAsset(ctx context.Context, candidate PurgeCandidate, trashedBefore *time.Time, actor string, moveBytes func() error, restoreBytes func()) error
	AssetStorage(ctx context.Context, assetID string) (storageKey string, live bool, found bool, err error)
}

// Purge permanently deletes an asset from Recently Deleted. The original is
// first renamed into .purging/ inside the database transaction that
// tombstones the row, and deleted only after that transaction commits, so a
// crash at any point leaves either the live asset with its bytes or a
// tombstone whose leftover bytes SweepPurging removes.
func (p *Processor) Purge(ctx context.Context, store PurgeStore, ownerID, assetID string, trashedBefore *time.Time, actor string) error {
	candidate, err := store.PurgeCandidate(ctx, ownerID, assetID, trashedBefore)
	if err != nil {
		return err
	}
	if !safeID.MatchString(candidate.ID) || !safeID.MatchString(candidate.OwnerID) {
		return ErrUploadResourceInconsistent
	}
	unlock := p.content.lock(candidate.StorageKey)
	defer unlock()
	original, err := p.volumes.Path(candidate.Volume, candidate.StorageKey)
	if err != nil {
		return err
	}
	folder, err := p.volumes.Holding(candidate.Volume)
	if err != nil {
		return err
	}
	holding := filepath.Join(folder, candidate.ID)
	moved := false
	moveBytes := func() error {
		if err := os.Rename(original, holding); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("set aside purged original: %w", err)
		}
		moved = true
		_ = syncDirectory(filepath.Dir(original))
		return syncDirectory(filepath.Dir(holding))
	}
	restoreBytes := func() {
		if moved {
			if err := os.Rename(holding, original); err == nil {
				_ = syncDirectory(filepath.Dir(original))
			}
		}
	}
	if err := store.PurgeAsset(ctx, candidate, trashedBefore, actor, moveBytes, restoreBytes); err != nil {
		return err
	}
	// The original goes last: SweepPurging finds unfinished purges by it.
	if err := p.removePreviews(candidate.ID); err != nil {
		return err
	}
	if err := os.Remove(holding); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("delete purged original: %w", err)
	}
	_ = syncDirectory(filepath.Dir(holding))
	if moved {
		p.volumes.Stored(candidate.Volume, -candidate.StoredSize)
	}
	return nil
}

// removePreviews deletes the pictures rendered from an asset, whoever owned it.
func (p *Processor) removePreviews(assetID string) error {
	for _, folder := range []string{"thumbnails", "displays"} {
		owners, err := os.ReadDir(filepath.Join(p.mediaRoot, folder))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("find purged previews: %w", err)
		}
		for _, owner := range owners {
			if !owner.IsDir() {
				continue
			}
			err := os.Remove(filepath.Join(p.mediaRoot, folder, owner.Name(), assetID))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("delete purged preview: %w", err)
			}
		}
	}
	return nil
}

// PurgeExpiredTrash permanently deletes assets binned before cutoff.
func (p *Processor) PurgeExpiredTrash(ctx context.Context, store PurgeStore, cutoff time.Time, limit int) (int, error) {
	candidates, err := store.ExpiredTrash(ctx, cutoff, p.volumes.Online(), limit)
	if err != nil {
		return 0, err
	}
	purged := 0
	for _, candidate := range candidates {
		if err := p.Purge(ctx, store, candidate.OwnerID, candidate.ID, &cutoff, "retention"); err != nil {
			if errors.Is(err, ErrNotFound) || errors.Is(err, storage.ErrDriveOffline) {
				continue
			}
			return purged, err
		}
		purged++
	}
	return purged, nil
}

// SweepPurging finishes purges interrupted by a crash on every connected
// drive: leftover bytes of a tombstoned asset are deleted, and bytes of an
// asset whose purge never committed are put back.
func (p *Processor) SweepPurging(ctx context.Context, store PurgeStore) error {
	for _, volume := range p.volumes.Online() {
		directory, err := p.volumes.Holding(volume)
		if errors.Is(err, storage.ErrDriveOffline) {
			continue
		}
		if err != nil {
			return err
		}
		entries, err := os.ReadDir(directory)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.IsDir() || !safeID.MatchString(entry.Name()) {
				continue
			}
			if err := p.finishPurge(ctx, store, volume, filepath.Join(directory, entry.Name())); err != nil {
				return err
			}
		}
		if len(entries) > 0 {
			if err := syncDirectory(directory); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *Processor) finishPurge(ctx context.Context, store PurgeStore, volume, path string) error {
	assetID := filepath.Base(path)
	key, _, _, err := store.AssetStorage(ctx, assetID)
	if err != nil {
		return err
	}
	// A purge that is still running holds this lock.
	unlock := p.content.lock(key)
	defer unlock()
	_, live, found, err := store.AssetStorage(ctx, assetID)
	if err != nil {
		return err
	}
	if found && live {
		original, err := p.volumes.Path(volume, key)
		if err != nil {
			return err
		}
		_, err = os.Stat(original)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.MkdirAll(filepath.Dir(original), 0o700); err != nil {
				return err
			}
			if err := os.Rename(path, original); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return syncDirectory(filepath.Dir(original))
		}
		if err != nil {
			return err
		}
	}
	if !live {
		if err := p.removePreviews(assetID); err != nil {
			return err
		}
	}
	// Purged (or unknown, or the live asset already has its bytes).
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// MediaRoot is the absolute media directory.
func (p *Processor) MediaRoot() string { return p.mediaRoot }

// Volumes is the drives originals are spread over.
func (p *Processor) Volumes() *storage.Set { return p.volumes }
