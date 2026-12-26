package library

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"family-photo-cloud/internal/media"
	"family-photo-cloud/internal/storage"
	"family-photo-cloud/internal/vault"
)

// MetadataVersion is bumped when extraction or preview rendering learns
// something new, so older assets are read again in the background.
const MetadataVersion = 2

const (
	// displayMaxPixels keeps phone screenshots at full size and leaves room to
	// zoom into a photo on a phone screen.
	displayMaxPixels = 4_000_000
	// serverThumbnailSide is the longer side of thumbnails the server renders.
	serverThumbnailSide = 400
)

// Maintenance does the library's background work for newly uploaded items:
// it reads capture metadata (date taken, size, camera, place, Live Photo
// pairing) and renders previews of JPEG, PNG and HEIC photos.
type Maintenance struct {
	Store    Store
	Volumes  *storage.Set
	MediaKey *vault.Key
	Location *time.Location
	Logger   *slog.Logger
}

// ProcessPending handles up to limit items and reports how many it did.
func (m *Maintenance) ProcessPending(ctx context.Context, limit int) (int, error) {
	pending, err := m.Store.PendingMetadata(ctx, MetadataVersion, m.Volumes.Online(), limit)
	if err != nil {
		return 0, err
	}
	for _, item := range pending {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if err := m.process(ctx, item); err != nil {
			return 0, err
		}
	}
	return len(pending), nil
}

func (m *Maintenance) process(ctx context.Context, item PendingMetadata) error {
	file, meta, err := m.read(item.StorageKey, item.OwnerID)
	if errors.Is(err, storage.ErrDriveOffline) {
		return err // read once the drive is back
	}
	if err != nil {
		// Missing or unreadable bytes are the integrity scrub's to report;
		// record the attempt so this item is not retried forever.
		m.Logger.Warn("read metadata", "asset_id", item.ID, "error", err)
		return m.Store.SkipMetadata(ctx, item.ID, MetadataVersion)
	}
	defer file.Close()
	// Saved before rendering, so a photo the decoder cannot survive is not
	// tried again on every start.
	if err := m.Store.SaveMetadata(ctx, item.ID, MetadataVersion, meta); err != nil {
		return err
	}
	if strings.HasPrefix(item.MediaType, "image/") {
		m.renderPreviews(ctx, item, file, meta.Orientation)
		// The photo may have been purged meanwhile, after its previews were.
		_, err := m.Store.Accessible(context.WithoutCancel(ctx), item.OwnerID, item.ID)
		if errors.Is(err, ErrNotFound) {
			_ = os.Remove(thumbnailPreview.path(m.Volumes.MainRoot(), item.OwnerID, item.ID))
			_ = os.Remove(displayPreview.path(m.Volumes.MainRoot(), item.OwnerID, item.ID))
		}
	}
	return nil
}

// faultReader remembers the first failed read. The parsers in package media
// treat bytes they cannot get like a damaged file and go on without them.
type faultReader struct {
	io.ReaderAt
	fault error
}

func (r *faultReader) ReadAt(p []byte, offset int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, offset)
	// A negative offset comes from a malformed file, not from the disk.
	if err != nil && offset >= 0 && r.fault == nil && !errors.Is(err, io.EOF) {
		r.fault = err
	}
	return n, err
}

// read opens an original and extracts what it says about itself. The error
// tells that the bytes could not be read, not that they made no sense.
func (m *Maintenance) read(storageKey, ownerID string) (*vault.Reader, media.Metadata, error) {
	file, err := m.Volumes.OpenOriginal(storageKey, ownerID, m.MediaKey)
	if err != nil {
		return nil, media.Metadata{}, err
	}
	reader := &faultReader{ReaderAt: file}
	meta, err := media.Extract(reader, file.Size(), m.Location)
	if reader.fault != nil {
		file.Close()
		return nil, media.Metadata{}, reader.fault
	}
	if err != nil && !errors.Is(err, media.ErrUnsupported) {
		m.Logger.Info("partial metadata", "storage_key", storageKey, "error", err)
	}
	return file, meta, nil
}

func (m *Maintenance) renderPreviews(ctx context.Context, item PendingMetadata, file io.ReadSeeker, orientation int) {
	if displayPreview.exists(m.Volumes.MainRoot(), item.OwnerID, item.ID) {
		return
	}
	if _, err := file.Seek(0, 0); err != nil {
		return
	}
	display, err := media.NewPreview(file, displayMaxPixels, orientation)
	if err != nil {
		if !errors.Is(err, media.ErrNotDecodable) {
			m.Logger.Info("render previews", "asset_id", item.ID, "error", err)
		}
		return // the owner's browser renders the thumbnail instead
	}
	// The thumbnail replaces one a browser may have made from the same photo.
	if err := thumbnailPreview.write(ctx, m.MediaKey, m.Volumes.MainRoot(), item.OwnerID, item.ID, display.Shrink(serverThumbnailSide)); err != nil {
		m.Logger.Warn("write thumbnail", "asset_id", item.ID, "error", err)
	}
	if err := displayPreview.write(ctx, m.MediaKey, m.Volumes.MainRoot(), item.OwnerID, item.ID, display); err != nil {
		m.Logger.Warn("write display preview", "asset_id", item.ID, "error", err)
	}
}
