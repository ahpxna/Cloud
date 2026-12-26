package library

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/draw"
	"image/jpeg"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"family-photo-cloud/internal/auth"
	"family-photo-cloud/internal/media"
	"family-photo-cloud/internal/vault"
)

// Previews are derived, replaceable JPEGs; originals are never touched. The
// server renders them for JPEG, PNG and HEIC photos. For everything else the
// owner's browser renders a thumbnail and uploads it once; the server never
// trusts those bytes as-is but decodes and re-encodes them within strict
// bounds.
type previewKind struct {
	name    string // last path segment and view-ticket kind
	folder  string // under the media root
	quality int
}

var (
	// thumbnailPreview fills grid tiles.
	thumbnailPreview = previewKind{name: auth.ViewThumbnail, folder: "thumbnails", quality: 80}
	// displayPreview fills the screen, so viewing does not need the original.
	displayPreview = previewKind{name: auth.ViewDisplay, folder: "displays", quality: 82}
)

const (
	thumbnailMaxUploadBytes = 512 << 10
	thumbnailMaxSide        = 640
	previewTicketTTL        = 2 * time.Hour
	previewCacheControl     = "private, max-age=3600"
)

// path returns "" for identifiers that are not safe file names.
func (kind previewKind) path(mediaRoot, ownerID, assetID string) string {
	if !safeID.MatchString(ownerID) || !safeID.MatchString(assetID) {
		return ""
	}
	return filepath.Join(mediaRoot, kind.folder, ownerID, assetID)
}

func (kind previewKind) exists(mediaRoot, ownerID, assetID string) bool {
	info, err := os.Stat(kind.path(mediaRoot, ownerID, assetID))
	return err == nil && info.Mode().IsRegular()
}

// write replaces the file atomically.
func (kind previewKind) write(ctx context.Context, key *vault.Key, mediaRoot, ownerID, assetID string, preview media.Preview) error {
	path := kind.path(mediaRoot, ownerID, assetID)
	if path == "" {
		return os.ErrInvalid
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	var jpegBytes bytes.Buffer
	if err := preview.WriteJPEG(&jpegBytes, kind.quality); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".preview-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if err := key.Encrypt(ctx, temporary, &jpegBytes, ownerID, int64(jpegBytes.Len())); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}

// previewURL links to a preview, or returns "" when there is none yet.
func (api *API) previewURL(principal auth.Principal, kind previewKind, ownerID, assetID string, now time.Time, protected bool) (string, error) {
	if !kind.exists(api.mediaRoot, ownerID, assetID) {
		return "", nil
	}
	return api.previewLink(principal, kind, assetID, now, protected)
}

// previewLink uses stable hourly tickets for visible assets and fresh URLs
// for hidden or trashed assets so old browser cache entries are not reused.
func (api *API) previewLink(principal auth.Principal, kind previewKind, assetID string, now time.Time, protected bool) (string, error) {
	ticketTime := now.Truncate(time.Hour)
	if protected {
		ticketTime = now
	}
	ticket, err := api.viewTickets.IssueView(principal, assetID, kind.name, ticketTime, previewTicketTTL)
	if err != nil {
		return "", err
	}
	return "/v1/assets/" + assetID + "/" + kind.name + "?ticket=" + url.QueryEscape(ticket), nil
}

func (api *API) servePreview(w http.ResponseWriter, r *http.Request, principal auth.Principal, assetID string, kind previewKind) {
	asset, err := api.store.Accessible(r.Context(), principal.UserID, assetID)
	if err != nil {
		api.writeStoreError(w, err, "could not load asset")
		return
	}
	file, err := os.Open(kind.path(api.mediaRoot, asset.OwnerID, asset.ID))
	if err != nil {
		writeProblem(w, http.StatusNotFound, kind.name+"_missing", kind.name+" not generated yet")
		return
	}
	reader, err := api.mediaKey.Open(file, asset.OwnerID)
	if err != nil {
		file.Close()
		writeProblem(w, http.StatusInternalServerError, "preview_read_failed", "could not read preview")
		return
	}
	defer reader.Close()
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", previewCacheControl)
	if asset.Hidden || asset.TrashedAt != nil {
		w.Header().Set("Cache-Control", "private, no-store")
	}
	http.ServeContent(w, r, kind.name+".jpg", reader.ModTime(), reader)
}

func (api *API) storeThumbnail(w http.ResponseWriter, r *http.Request, principal auth.Principal, assetID string) {
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "image/jpeg" {
		writeProblem(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "thumbnail must be image/jpeg")
		return
	}
	asset, err := api.store.Accessible(r.Context(), principal.UserID, assetID)
	if err != nil {
		api.writeStoreError(w, err, "could not load asset")
		return
	}
	// Only the owner's devices write previews of their photos.
	if asset.OwnerID != principal.UserID {
		writeProblem(w, http.StatusForbidden, "forbidden", "only the owner can set a thumbnail")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, thumbnailMaxUploadBytes))
	if err != nil {
		writeProblem(w, http.StatusRequestEntityTooLarge, "thumbnail_too_large", "thumbnail must be at most 512 KiB")
		return
	}
	// Check dimensions before decoding pixels so a crafted header cannot
	// trigger a huge allocation.
	config, err := jpeg.DecodeConfig(bytes.NewReader(body))
	if err != nil || config.Width < 1 || config.Height < 1 ||
		config.Width > thumbnailMaxSide || config.Height > thumbnailMaxSide {
		writeProblem(w, http.StatusUnprocessableEntity, "invalid_thumbnail", "thumbnail must be a JPEG of at most 640x640")
		return
	}
	decoded, err := jpeg.Decode(bytes.NewReader(body))
	if err != nil {
		writeProblem(w, http.StatusUnprocessableEntity, "invalid_thumbnail", "thumbnail could not be decoded")
		return
	}
	pixels := image.NewRGBA(image.Rect(0, 0, config.Width, config.Height))
	draw.Draw(pixels, pixels.Bounds(), decoded, decoded.Bounds().Min, draw.Src)
	if err := thumbnailPreview.write(r.Context(), api.mediaKey, api.mediaRoot, asset.OwnerID, asset.ID, media.Preview{Image: pixels}); err != nil {
		writeProblem(w, http.StatusInternalServerError, "thumbnail_store_failed", "could not store thumbnail")
		return
	}
	// The photo may have been purged while its thumbnail was on the way.
	if _, err := api.store.Accessible(context.WithoutCancel(r.Context()), asset.OwnerID, asset.ID); errors.Is(err, ErrNotFound) {
		_ = os.Remove(thumbnailPreview.path(api.mediaRoot, asset.OwnerID, asset.ID))
		api.writeStoreError(w, err, "could not load asset")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
