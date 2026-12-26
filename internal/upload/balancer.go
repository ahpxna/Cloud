package upload

import (
	"context"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"family-photo-cloud/internal/storage"
)

// settledSpread ends a run: drives this close, in percent, count as even.
const settledSpread = 0.5

// Balancer moves originals between drives in the background.
type Balancer struct {
	processor *Processor
	volumes   *storage.Set
	store     storage.MoveStore
	settings  func() storage.BalancerSettings
	location  *time.Location
	logger    *slog.Logger
	wake      chan struct{}

	mu      sync.Mutex
	status  storage.BalancerStatus
	forced  bool
	damaged map[string]bool
}

func NewBalancer(processor *Processor, store storage.MoveStore, settings func() storage.BalancerSettings, location *time.Location, logger *slog.Logger) *Balancer {
	if location == nil {
		location = time.Local
	}
	return &Balancer{
		processor: processor, volumes: processor.volumes, store: store, settings: settings,
		location: location, logger: logger, wake: make(chan struct{}, 1),
		status: storage.BalancerStatus{State: "idle"}, damaged: map[string]bool{},
	}
}

// Status is safe to call at any time.
func (b *Balancer) Status() storage.BalancerStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	status := b.status
	status.Spread = b.volumes.Spread()
	for id := range b.damaged {
		status.Damaged = append(status.Damaged, id)
	}
	return status
}

// RunNow evens out the drives once, whatever the schedule says.
func (b *Balancer) RunNow() {
	b.mu.Lock()
	b.forced = true
	b.damaged = map[string]bool{}
	b.mu.Unlock()
	b.Wake()
}

// Stop ends a run started with RunNow after the current file.
func (b *Balancer) Stop() {
	b.mu.Lock()
	b.forced = false
	b.mu.Unlock()
}

// Wake makes the balancer look at the drives again.
func (b *Balancer) Wake() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// Run works until ctx ends.
func (b *Balancer) Run(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if err := b.volumes.Refresh(ctx); err != nil && ctx.Err() == nil {
			b.logger.Error("look at photo drives", "error", err)
		} else if err == nil {
			b.pass(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-b.wake:
		}
	}
}

func (b *Balancer) note(change func(*storage.BalancerStatus)) {
	b.mu.Lock()
	change(&b.status)
	b.mu.Unlock()
}

// pass finishes interrupted moves and then moves files until nothing is left
// to improve.
func (b *Balancer) pass(ctx context.Context) {
	if err := b.finishMoves(ctx); err != nil {
		if ctx.Err() == nil {
			b.logger.Error("finish interrupted photo moves", "error", err)
			b.note(func(status *storage.BalancerStatus) { status.LastError = err.Error() })
		}
		return
	}
	skip := map[string]bool{}
	running := false
	for ctx.Err() == nil {
		plan, ok := b.next(running, skip)
		if !ok {
			break
		}
		if !running {
			running = true
			now := time.Now()
			b.note(func(status *storage.BalancerStatus) {
				*status = storage.BalancerStatus{StartedAt: &now}
			})
		}
		moved, err := b.moveOne(ctx, plan)
		if err != nil {
			if ctx.Err() == nil {
				b.logger.Error("move photo to another drive", "from", plan.From, "to", plan.To, "error", err)
				b.note(func(status *storage.BalancerStatus) { status.LastError = err.Error() })
			}
			break
		}
		if !moved {
			skip[plan.From] = true
		}
	}
	if running {
		now := time.Now()
		b.note(func(status *storage.BalancerStatus) {
			status.State, status.FinishedAt = "idle", &now
			status.From, status.To, status.FileBytes, status.DoneBytes = "", "", 0, 0
		})
		b.logger.Info("photo drives evened out", "moved_files", b.Status().MovedFiles, "spread_percent", b.volumes.Spread())
	}
	b.Stop()
}

func (b *Balancer) next(running bool, skip map[string]bool) (storage.Plan, bool) {
	settings := b.settings()
	b.mu.Lock()
	forced := b.forced
	b.mu.Unlock()
	hour := time.Now().In(b.location).Hour()
	balance := forced || (settings.Enabled && (!settings.NightOnly || (hour >= 1 && hour < 6)))
	threshold := settings.Threshold
	if forced || running {
		threshold = settledSpread
	}
	return b.volumes.Plan(balance, threshold, skip)
}

// moveOne moves the largest file that helps. False means there is none.
func (b *Balancer) moveOne(ctx context.Context, plan storage.Plan) (bool, error) {
	b.mu.Lock()
	skip := make([]string, 0, len(b.damaged))
	for id := range b.damaged {
		skip = append(skip, id)
	}
	b.mu.Unlock()
	files, err := b.store.LargestFiles(ctx, plan.From, plan.MaxBytes, skip, 1)
	if err != nil || len(files) == 0 {
		return false, err
	}
	file := files[0]
	state := "balancing"
	if plan.Draining {
		state = "draining"
	}
	b.note(func(status *storage.BalancerStatus) {
		status.State, status.From, status.To = state, plan.From, plan.To
		status.FileBytes, status.DoneBytes = file.Size, 0
	})
	err = b.processor.move(ctx, b.store, file, plan.To, b.pace())
	if errors.Is(err, storage.ErrDamaged) || errors.Is(err, fs.ErrNotExist) {
		b.logger.Error("photo does not match its recorded hash and was not moved", "asset_id", file.AssetID, "drive", plan.From, "error", err)
		b.mu.Lock()
		b.damaged[file.AssetID] = true
		b.mu.Unlock()
		return true, nil
	}
	if err != nil {
		return false, err
	}
	b.note(func(status *storage.BalancerStatus) {
		status.MovedFiles++
		status.MovedBytes += file.Size
	})
	return true, nil
}

// pace slows copying to the configured speed and reports progress.
func (b *Balancer) pace() func(int) {
	started := time.Now()
	var copied int64
	return func(count int) {
		copied += int64(count)
		b.note(func(status *storage.BalancerStatus) { status.DoneBytes = copied })
		if limit := b.settings().MaxBytesPerSecond; limit > 0 {
			due := time.Duration(float64(copied) / float64(limit) * float64(time.Second))
			if wait := due - time.Since(started); wait > 0 {
				time.Sleep(wait)
			}
		}
	}
}

// finishMoves deletes copies that a move or a crash left behind.
func (b *Balancer) finishMoves(ctx context.Context) error {
	leftovers, err := b.store.Leftovers(ctx)
	if err != nil {
		return err
	}
	for _, leftover := range leftovers {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := b.processor.discardLeftover(ctx, b.store, leftover)
		if err != nil && !errors.Is(err, storage.ErrDriveOffline) && !errors.Is(err, storage.ErrUnknownDrive) {
			return err
		}
	}
	return nil
}

// keyLock is the content lock of a stored file: originals/<owner>/<xx>/<hash>.
func (p *Processor) keyLock(key string) func() {
	parts := strings.Split(key, "/")
	if len(parts) == 4 {
		return p.content.lock(parts[1] + "/" + parts[3])
	}
	return p.content.lock(key)
}

// move copies a file to another drive, points the photo at the copy and then
// deletes the old one, in that order.
func (p *Processor) move(ctx context.Context, store storage.MoveStore, planned storage.File, to string, pace func(int)) error {
	unlock := p.content.lock(planned.OwnerID + "/" + hex.EncodeToString(planned.Hash[:]))
	defer unlock()
	file, ok, err := store.LiveFile(ctx, planned.AssetID)
	if err != nil {
		return err
	}
	if !ok || file.Volume != planned.Volume || file.Volume == to {
		return nil
	}
	from := file.Volume
	sourcePath, err := p.volumes.Path(from, file.Key)
	if err != nil {
		return err
	}
	source, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer source.Close()
	if err := store.BeginMove(ctx, file.AssetID, to); err != nil {
		return err
	}
	if err := p.volumes.CopyIn(ctx, source, to, file.Key, file.AssetID, file.Hash, file.Size, pace); err != nil {
		if errors.Is(err, storage.ErrDamaged) {
			_ = store.ForgetLeftover(ctx, file.AssetID, to)
		}
		return err
	}
	if err := store.FinishMove(ctx, file.AssetID, from, to); err != nil {
		return err
	}
	p.volumes.Stored(to, file.Size)
	if err := p.removeCopy(from, file.Key); err != nil {
		return err
	}
	p.volumes.Stored(from, -file.Size)
	return store.ForgetLeftover(ctx, file.AssetID, from)
}

func (p *Processor) removeCopy(volume, key string) error {
	path, err := p.volumes.Path(volume, key)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := syncDirectory(filepath.Dir(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// discardLeftover deletes a copy the photo does not use. The copy the photo
// does use is checked first; if that one is gone, the leftover takes over.
func (p *Processor) discardLeftover(ctx context.Context, store storage.MoveStore, leftover storage.Leftover) error {
	unlock := p.keyLock(leftover.Key)
	defer unlock()
	if leftover.Live != "" && leftover.Live != leftover.Volume {
		used, err := p.volumes.Path(leftover.Live, leftover.Key)
		if err != nil {
			return err
		}
		spare, err := p.volumes.Path(leftover.Volume, leftover.Key)
		if err != nil {
			return err
		}
		if info, err := os.Stat(used); err != nil || info.Size() != leftover.Size {
			hash, size, spareErr := hashAndSync(ctx, spare)
			if spareErr != nil || size != leftover.Size || hash != leftover.Hash {
				return errors.New("no complete copy of a moved photo was found")
			}
			return store.AdoptLeftover(ctx, leftover)
		}
	}
	if leftover.Live != leftover.Volume {
		if err := p.removeCopy(leftover.Volume, leftover.Key); err != nil {
			return err
		}
	}
	return store.ForgetLeftover(ctx, leftover.AssetID, leftover.Volume)
}
