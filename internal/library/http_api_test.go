package library

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"family-photo-cloud/internal/auth"
	"family-photo-cloud/internal/media"
	"family-photo-cloud/internal/upload"
	"family-photo-cloud/internal/vault"
)

const (
	ownerA = "10000000-0000-4000-8000-000000000001"
	ownerB = "20000000-0000-4000-8000-000000000002"
)

type fakeAssets struct {
	assets []upload.Asset
}

func (f *fakeAssets) ListAssets(_ context.Context, owner string, before *upload.AssetCursor, limit int) ([]upload.Asset, error) {
	owned := make([]upload.Asset, 0)
	for _, asset := range f.assets {
		if asset.OwnerID != owner {
			continue
		}
		if before != nil && !(asset.CreatedAt.Before(before.CreatedAt) ||
			(asset.CreatedAt.Equal(before.CreatedAt) && asset.ID < before.ID)) {
			continue
		}
		owned = append(owned, asset)
	}
	sort.Slice(owned, func(i, j int) bool {
		if owned[i].CreatedAt.Equal(owned[j].CreatedAt) {
			return owned[i].ID > owned[j].ID
		}
		return owned[i].CreatedAt.After(owned[j].CreatedAt)
	})
	if len(owned) > limit {
		owned = owned[:limit]
	}
	return owned, nil
}

func (f *fakeAssets) AssetByID(_ context.Context, owner, id string) (upload.Asset, error) {
	for _, asset := range f.assets {
		if asset.ID == id && asset.OwnerID == owner {
			return asset, nil
		}
	}
	return upload.Asset{}, upload.ErrNotFound
}

type libraryFixture struct {
	t      *testing.T
	api    *API
	root   string
	assets *fakeAssets
}

func newLibraryFixture(t *testing.T) *libraryFixture {
	t.Helper()
	root := t.TempDir()
	assets := &fakeAssets{}
	key, err := vault.NewKey(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	api, err := NewAPI(assets, root, key)
	if err != nil {
		t.Fatal(err)
	}
	return &libraryFixture{t: t, api: api, root: root, assets: assets}
}

func (f *libraryFixture) addAsset(id, owner string, content []byte, created time.Time) upload.Asset {
	f.t.Helper()
	hash := sha256.Sum256(content)
	name, err := f.api.mediaKey.Name(owner, hash)
	if err != nil {
		f.t.Fatal(err)
	}
	key := filepath.ToSlash(filepath.Join("originals", owner, name[:2], name))
	path := filepath.Join(f.root, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		f.t.Fatal(err)
	}
	var encrypted bytes.Buffer
	if err := f.api.mediaKey.Encrypt(f.t.Context(), &encrypted, bytes.NewReader(content), owner, int64(len(content))); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, encrypted.Bytes(), 0o600); err != nil {
		f.t.Fatal(err)
	}
	asset := upload.Asset{
		ID: id, OwnerID: owner, StorageKey: key, OriginalFilename: id + ".jpg",
		MediaType: "image/jpeg", ByteSize: int64(len(content)), ContentSHA256: hash, CreatedAt: created,
	}
	f.assets.assets = append(f.assets.assets, asset)
	return asset
}

func (f *libraryFixture) serve(method, target, owner string, headers map[string]string) *httptest.ResponseRecorder {
	f.t.Helper()
	request := httptest.NewRequest(method, target, nil)
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	if owner != "" {
		request = request.WithContext(auth.WithPrincipal(request.Context(), auth.Principal{
			UserID: owner, SessionID: "90000000-0000-4000-8000-000000000009",
		}))
	}
	recorder := httptest.NewRecorder()
	f.api.ServeHTTP(recorder, request)
	return recorder
}

type sharedDownloadStore struct {
	Store
	shared bool
}

func (s *sharedDownloadStore) Accessible(ctx context.Context, viewer, id string) (Item, error) {
	if s.shared && viewer == ownerB {
		viewer = ownerA
	}
	return s.Store.Accessible(ctx, viewer, id)
}

func TestDownloadRechecksRevokedAccess(t *testing.T) {
	f := newLibraryFixture(t)
	f.addAsset("shared", ownerA, []byte("private original"), time.Now())
	store := &sharedDownloadStore{Store: f.api.store, shared: true}
	f.api.store = store
	item, err := store.Accessible(context.Background(), ownerB, "shared")
	if err != nil {
		t.Fatal(err)
	}
	id, err := f.api.downloads.put(downloadSet{
		ownerID: ownerB, sessionID: "90000000-0000-4000-8000-000000000009",
		items: []Item{item}, expires: time.Now().Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	target := "/v1/assets/download/" + id
	if response := f.serve(http.MethodGet, target, ownerB, nil); response.Code != http.StatusOK {
		t.Fatalf("shared download = %d", response.Code)
	}
	store.shared = false
	if response := f.serve(http.MethodGet, target, ownerB, nil); response.Code != http.StatusNotFound {
		t.Fatalf("download after revocation = %d, body contains %d bytes", response.Code, response.Body.Len())
	}
}

func TestArchiveNamesDoNotOverwriteOtherOriginals(t *testing.T) {
	used := map[string]int{}
	seen := map[string]bool{}
	for _, name := range []string{"photo.jpg", "photo.jpg", "photo (2).jpg", "PHOTO.JPG", "photo (3).jpg"} {
		got := uniqueArchiveName(name, used)
		if seen[strings.ToLower(got)] {
			t.Fatalf("duplicate archive entry %q for %q", got, name)
		}
		seen[strings.ToLower(got)] = true
	}
}

func TestDownloadRejectsIncompleteOriginals(t *testing.T) {
	for _, missing := range []bool{true, false} {
		f := newLibraryFixture(t)
		asset := f.addAsset("original", ownerA, []byte("complete original"), time.Now())
		item, err := f.api.store.Accessible(context.Background(), ownerA, asset.ID)
		if err != nil {
			t.Fatal(err)
		}
		id, err := f.api.downloads.put(downloadSet{
			ownerID: ownerA, sessionID: "90000000-0000-4000-8000-000000000009",
			items: []Item{item}, expires: time.Now().Add(time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(f.root, filepath.FromSlash(asset.StorageKey))
		if missing {
			err = os.Remove(path)
		} else {
			err = os.Truncate(path, 1)
		}
		if err != nil {
			t.Fatal(err)
		}
		response := f.serve(http.MethodGet, "/v1/assets/download/"+id, ownerA, nil)
		if response.Code < 400 {
			t.Errorf("incomplete original (missing=%v) produced a successful ZIP: status=%d bytes=%d", missing, response.Code, response.Body.Len())
		}
	}
}

func TestListIsOwnerScopedAndPaginates(t *testing.T) {
	fixture := newLibraryFixture(t)
	base := time.Date(2026, time.October, 1, 12, 0, 0, 0, time.UTC)
	for index, id := range []string{"a1", "a2", "a3"} {
		fixture.addAsset(id, ownerA, []byte("photo-"+id), base.Add(time.Duration(index)*time.Minute))
	}
	fixture.addAsset("b1", ownerB, []byte("other family member"), base.Add(time.Hour))

	type page struct {
		Assets []struct {
			ID          string `json:"id"`
			OriginalURL string `json:"original_url"`
		} `json:"assets"`
		NextCursor string `json:"next_cursor"`
	}
	var seen []string
	cursor := ""
	for range 3 {
		target := "/v1/assets?limit=2"
		if cursor != "" {
			target += "&cursor=" + cursor
		}
		response := fixture.serve(http.MethodGet, target, ownerA, nil)
		if response.Code != http.StatusOK {
			t.Fatalf("list status = %d: %s", response.Code, response.Body)
		}
		var decoded page
		if err := json.NewDecoder(response.Body).Decode(&decoded); err != nil {
			t.Fatal(err)
		}
		for _, asset := range decoded.Assets {
			seen = append(seen, asset.ID)
			if asset.OriginalURL != "/v1/assets/"+asset.ID+"/original" {
				t.Fatalf("unexpected original URL %q", asset.OriginalURL)
			}
		}
		cursor = decoded.NextCursor
		if cursor == "" {
			break
		}
	}
	if len(seen) != 3 || seen[0] != "a3" || seen[1] != "a2" || seen[2] != "a1" {
		t.Fatalf("paginated IDs = %v, want newest-first a3,a2,a1 without other owners", seen)
	}

	for _, target := range []string{"/v1/assets?limit=0", "/v1/assets?limit=101", "/v1/assets?cursor=not-base64!"} {
		if response := fixture.serve(http.MethodGet, target, ownerA, nil); response.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", target, response.Code)
		}
	}
	if response := fixture.serve(http.MethodGet, "/v1/assets", "", nil); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated list status = %d", response.Code)
	}
	if response := fixture.serve(http.MethodPost, "/v1/assets", ownerA, nil); response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d", response.Code)
	}
}

func TestOriginalEnforcesOwnershipIntegrityAndRanges(t *testing.T) {
	fixture := newLibraryFixture(t)
	content := []byte("verified original bytes")
	asset := fixture.addAsset("a1", ownerA, content, time.Now())

	response := fixture.serve(http.MethodGet, "/v1/assets/a1/original", ownerA, nil)
	if response.Code != http.StatusOK || response.Body.String() != string(content) {
		t.Fatalf("owner download = %d %q", response.Code, response.Body)
	}
	wantTag := `"sha256-` + hex.EncodeToString(asset.ContentSHA256[:]) + `"`
	if response.Header().Get("ETag") != wantTag || response.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("headers = %v", response.Header())
	}

	ranged := fixture.serve(http.MethodGet, "/v1/assets/a1/original", ownerA, map[string]string{
		"Range": "bytes=9-16", "If-Range": wantTag,
	})
	if ranged.Code != http.StatusPartialContent || ranged.Body.String() != string(content[9:17]) {
		t.Fatalf("range = %d %q", ranged.Code, ranged.Body)
	}
	staleRange := fixture.serve(http.MethodGet, "/v1/assets/a1/original", ownerA, map[string]string{
		"Range": "bytes=9-16", "If-Range": `"sha256-other"`,
	})
	if staleRange.Code != http.StatusOK || staleRange.Body.String() != string(content) {
		t.Fatalf("mismatched If-Range must return the full original, got %d", staleRange.Code)
	}

	if response := fixture.serve(http.MethodGet, "/v1/assets/a1/original", ownerB, nil); response.Code != http.StatusNotFound {
		t.Fatalf("cross-owner download status = %d, want 404", response.Code)
	}
	for _, target := range []string{"/v1/assets//original", "/v1/assets/a/b/original"} {
		if response := fixture.serve(http.MethodGet, target, ownerA, nil); response.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404", target, response.Code)
		}
	}

	fixture.assets.assets[0].ByteSize++
	if response := fixture.serve(http.MethodGet, "/v1/assets/a1/original", ownerA, nil); response.Code != http.StatusConflict {
		t.Fatalf("size mismatch status = %d, want 409", response.Code)
	}
	fixture.assets.assets[0].ByteSize--

	for _, key := range []string{"../outside", "/etc/passwd", "originals/../../outside", ""} {
		fixture.assets.assets[0].StorageKey = key
		if response := fixture.serve(http.MethodGet, "/v1/assets/a1/original", ownerA, nil); response.Code != http.StatusInternalServerError {
			t.Fatalf("storage key %q status = %d, want 500", key, response.Code)
		}
	}
	fixture.assets.assets[0].StorageKey = filepath.ToSlash(filepath.Join("originals", ownerA, "ab", strings.Repeat("ab", 32)))
	if response := fixture.serve(http.MethodGet, "/v1/assets/a1/original", ownerA, nil); response.Code != http.StatusGone {
		t.Fatalf("missing bytes status = %d, want 410", response.Code)
	}
}

// A slow phone downloading a large video must not be cut off by the server's
// absolute write timeout while bytes are still flowing.
func TestOriginalDownloadOutlivesServerWriteTimeoutWhileProgressing(t *testing.T) {
	fixture := newLibraryFixture(t)
	content := make([]byte, 16<<20)
	for index := range content {
		content[index] = byte(index)
	}
	fixture.addAsset("video", ownerA, content, time.Now())
	fixture.api.writeIdleTimeout = 500 * time.Millisecond

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(auth.WithPrincipal(r.Context(), auth.Principal{UserID: ownerA, SessionID: "s"}))
		fixture.api.ServeHTTP(w, r)
	}))
	server.Config.WriteTimeout = 300 * time.Millisecond
	server.Start()
	defer server.Close()

	response, err := server.Client().Get(server.URL + "/v1/assets/video/original")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	received := 0
	buffer := make([]byte, 256<<10)
	for {
		count, err := response.Body.Read(buffer)
		received += count
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("download failed after %d of %d bytes: %v", received, len(content), err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if received != len(content) {
		t.Fatalf("received %d of %d bytes", received, len(content))
	}
}

func jpegBytes(t *testing.T, width, height int) []byte {
	t.Helper()
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	for x := 0; x < width; x++ {
		for y := 0; y < height; y++ {
			canvas.Set(x, y, color.RGBA{uint8(x), uint8(y), 128, 255})
		}
	}
	var buffer bytes.Buffer
	if err := jpeg.Encode(&buffer, canvas, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func (f *libraryFixture) put(target, owner, contentType string, body []byte) *httptest.ResponseRecorder {
	f.t.Helper()
	request := httptest.NewRequest(http.MethodPut, target, bytes.NewReader(body))
	request.Header.Set("Content-Type", contentType)
	request = request.WithContext(auth.WithPrincipal(request.Context(), auth.Principal{
		UserID: owner, SessionID: "90000000-0000-4000-8000-000000000009",
	}))
	recorder := httptest.NewRecorder()
	f.api.ServeHTTP(recorder, request)
	return recorder
}

func TestThumbnailIsValidatedReencodedAndListed(t *testing.T) {
	fixture := newLibraryFixture(t)
	tokens, err := auth.NewAccessTokenManager([]byte(strings.Repeat("t", 32)), auth.DefaultIssuer, auth.DefaultAudience)
	if err != nil {
		t.Fatal(err)
	}
	fixture.api.EnableViewTickets(tokens)
	fixture.addAsset("a1", ownerA, []byte("an original HEIC the server cannot decode"), time.Now())

	listed := func() string {
		response := fixture.serve(http.MethodGet, "/v1/assets?tickets=1", ownerA, nil)
		var page struct {
			Assets []struct {
				ThumbnailURL string `json:"thumbnail_url"`
			} `json:"assets"`
		}
		if err := json.NewDecoder(response.Body).Decode(&page); err != nil || len(page.Assets) != 1 {
			t.Fatalf("list = %s err=%v", response.Body, err)
		}
		return page.Assets[0].ThumbnailURL
	}
	if listed() != "" {
		t.Fatal("thumbnail_url listed before one exists")
	}
	if response := fixture.serve(http.MethodGet, "/v1/assets/a1/thumbnail", ownerA, nil); response.Code != http.StatusNotFound {
		t.Fatalf("missing thumbnail status = %d", response.Code)
	}

	cases := []struct {
		name        string
		owner       string
		contentType string
		body        []byte
		want        int
	}{
		{"wrong content type", ownerA, "image/png", jpegBytes(t, 10, 10), http.StatusUnsupportedMediaType},
		{"not a JPEG", ownerA, "image/jpeg", []byte("\x89PNG\r\n\x1a\nnot really"), http.StatusUnprocessableEntity},
		{"too many pixels", ownerA, "image/jpeg", jpegBytes(t, 641, 100), http.StatusUnprocessableEntity},
		{"too many bytes", ownerA, "image/jpeg", bytes.Repeat([]byte{0xFF}, 513<<10), http.StatusRequestEntityTooLarge},
		{"another owner", ownerB, "image/jpeg", jpegBytes(t, 10, 10), http.StatusNotFound},
	}
	for _, testCase := range cases {
		if response := fixture.put("/v1/assets/a1/thumbnail", testCase.owner, testCase.contentType, testCase.body); response.Code != testCase.want {
			t.Errorf("%s: status %d, want %d", testCase.name, response.Code, testCase.want)
		}
	}

	sent := jpegBytes(t, 320, 240)
	if response := fixture.put("/v1/assets/a1/thumbnail", ownerA, "image/jpeg", sent); response.Code != http.StatusNoContent {
		t.Fatalf("store status = %d: %s", response.Code, response.Body)
	}
	if listed() == "" {
		t.Fatal("thumbnail_url missing after upload")
	}
	served := fixture.serve(http.MethodGet, "/v1/assets/a1/thumbnail", ownerA, nil)
	if served.Code != http.StatusOK || served.Header().Get("Content-Type") != "image/jpeg" ||
		served.Header().Get("Cache-Control") != previewCacheControl {
		t.Fatalf("served thumbnail = %d %v", served.Code, served.Header())
	}
	if bytes.Equal(served.Body.Bytes(), sent) {
		t.Fatal("thumbnail bytes were stored as sent instead of re-encoded")
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(served.Body.Bytes()))
	if err != nil || format != "jpeg" || config.Width != 320 || config.Height != 240 {
		t.Fatalf("served thumbnail config = %#v %q err=%v", config, format, err)
	}
	if response := fixture.serve(http.MethodGet, "/v1/assets/a1/thumbnail", ownerB, nil); response.Code != http.StatusNotFound {
		t.Fatalf("cross-owner thumbnail status = %d", response.Code)
	}
}

type pendingPreviewStore struct {
	Store
	item PendingMetadata
}

func (s pendingPreviewStore) PendingMetadata(context.Context, int, []string, int) ([]PendingMetadata, error) {
	return []PendingMetadata{s.item}, nil
}

func (pendingPreviewStore) SaveMetadata(context.Context, string, int, media.Metadata) error {
	return nil
}

func TestOriginalAndPreviewsKeepPlaintextOffDisk(t *testing.T) {
	f := newLibraryFixture(t)
	ctx := t.Context()
	marker := []byte("plaintext marker from the uploaded photograph")
	content := append(jpegBytes(t, 32, 24), marker...)
	repository := upload.NewMemoryRepository()
	processor, err := upload.NewProcessor(repository, f.root, f.api.mediaKey)
	if err != nil {
		t.Fatal(err)
	}
	size := int64(len(content))
	session, _, err := repository.CreateSession(ctx, upload.CreateSessionInput{
		OwnerID: ownerA, ClientAssetID: "marker", OriginalFilename: "marker.jpg", MediaType: "image/jpeg",
		ExpectedSize: size, ClientSHA256: sha256.Sum256(content), ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.ClaimTusCreation(ctx, session.ID, ownerA, size); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(processor.StagingDirectory(), session.ID), content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := repository.MarkReceived(ctx, session.ID, size); err != nil {
		t.Fatal(err)
	}
	if err := processor.Process(ctx, session.ID); err != nil {
		t.Fatal(err)
	}
	session, err = repository.SessionByID(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	store := pendingPreviewStore{
		Store: legacyStore{assets: repository},
		item:  PendingMetadata{ID: session.AssetID, OwnerID: ownerA, StorageKey: session.FinalStorageKey, MediaType: session.MediaType},
	}
	f.api.store = store
	maintenance := Maintenance{Store: store, Volumes: f.api.volumes, MediaKey: f.api.mediaKey, Logger: slog.New(slog.DiscardHandler), Location: time.UTC}
	if count, err := maintenance.ProcessPending(ctx, 1); err != nil || count != 1 {
		t.Fatalf("render previews: processed=%d err=%v", count, err)
	}

	for dir, route := range map[string]string{"originals": "original", "displays": "display", "thumbnails": "thumbnail"} {
		response := f.serve(http.MethodGet, "/v1/assets/"+session.AssetID+"/"+route, ownerA, nil)
		if response.Code != http.StatusOK {
			t.Fatalf("%s HTTP status = %d", route, response.Code)
		}
		plaintext := response.Body.Bytes()
		if dir == "originals" && !bytes.Equal(plaintext, content) {
			t.Fatal("downloaded original did not match the upload")
		}
		if _, err := jpeg.Decode(bytes.NewReader(plaintext)); err != nil {
			t.Fatalf("%s did not decrypt to a JPEG: %v", route, err)
		}
		count := 0
		err := filepath.WalkDir(filepath.Join(f.root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			count++
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if filepath.Ext(path) != "" || bytes.Contains(raw, marker) || bytes.Contains(raw, plaintext[:16]) {
				t.Errorf("%s contains a plaintext marker or has an extension", path)
			}
			if owner, err := vault.Owner(bytes.NewReader(raw)); err != nil || owner != ownerA {
				t.Errorf("%s has no vault header for the owner: %v", path, err)
			}
			return nil
		})
		if err != nil || count != 1 {
			t.Fatalf("%s: saw %d ciphertext files, err=%v", dir, count, err)
		}
	}
}
