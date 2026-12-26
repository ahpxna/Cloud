//go:build integration

package admin_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"family-photo-cloud/internal/account"
	"family-photo-cloud/internal/admin"
	"family-photo-cloud/internal/auth"
	"family-photo-cloud/internal/backup"
	"family-photo-cloud/internal/database"
	"family-photo-cloud/internal/gateway"
	"family-photo-cloud/internal/library"
	"family-photo-cloud/internal/settings"
	"family-photo-cloud/internal/storage"
	"family-photo-cloud/internal/upload"
	"family-photo-cloud/internal/vault"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestPanelAccess signs in through the real gateway and checks who may read,
// who may change, and what a change is refused for.
func TestPanelAccess(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint32(listener.Addr().(*net.TCPAddr).Port)
	listener.Close()
	root := t.TempDir()
	configuration := embeddedpostgres.DefaultConfig().Port(port).Database("photo_cloud").Username("photo_cloud").
		Password("test-only-password").RuntimePath(filepath.Join(root, "runtime")).DataPath(filepath.Join(root, "data")).
		CachePath(filepath.Join(root, "cache")).Logger(io.Discard)
	postgres := embeddedpostgres.NewDatabase(configuration)
	if err := postgres.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = postgres.Stop() })
	ctx := context.Background()
	_, file, _, _ := runtime.Caller(0)
	migrations, err := database.LoadMigrations(filepath.Join(filepath.Dir(file), "..", "..", "db", "migrations"))
	if err != nil {
		t.Fatal(err)
	}
	connection, err := pgx.Connect(ctx, configuration.GetConnectionURL())
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Apply(ctx, connection, migrations, 0); err != nil {
		t.Fatal(err)
	}
	connection.Close(ctx)
	pool, err := pgxpool.New(ctx, configuration.GetConnectionURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	people := account.NewAdminRepository(pool)
	const password = "synthetic test password"
	hash, err := account.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, role := range []string{"admin", "member"} {
		if ids[role], err = people.CreateUser(ctx, role+"@example.invalid", hash, role); err != nil {
			t.Fatal(err)
		}
	}

	logger := slog.New(slog.DiscardHandler)
	live, err := settings.Load(ctx, pool, settings.Defaults(1e9, 6, 2), nil)
	if err != nil {
		t.Fatal(err)
	}
	mediaRoot := filepath.Join(root, "media")
	drives := storage.NewPostgresStore(pool)
	volumes, err := storage.Open(ctx, storage.Config{MainRoot: mediaRoot, Store: drives, Policy: func() storage.Policy { return live.Values().Policy() }})
	if err != nil {
		t.Fatal(err)
	}
	key := []byte(strings.Repeat("k", 32))
	tokens, err := auth.NewAccessTokenManager(key, auth.DefaultIssuer, auth.DefaultAudience)
	if err != nil {
		t.Fatal(err)
	}
	mediaKey, err := vault.NewKey(key)
	if err != nil {
		t.Fatal(err)
	}
	server, err := gateway.New(gateway.Config{
		MediaKey:   mediaKey,
		Repository: upload.NewPostgresRepository(pool), Accounts: account.NewPostgresRepository(pool), Tokens: tokens,
		MediaRoot: mediaRoot, MaxUploadBytes: 1 << 30, ChunkBytes: 1 << 20, MinimumFreeBytes: 1,
		LoginThrottleHMACKey: key, GlobalLoginRatePerSecond: 100, GlobalLoginBurst: 100,
		MFAEncryptionKey: key, RefreshRetryEncryptionKey: key, Library: library.NewPostgresStore(pool),
		Volumes: volumes, Moves: drives, Logger: logger,
		Balancing: func() storage.BalancerSettings { return live.Values().Balancer() },
		Limits:    func() gateway.Limits { return live.Values().Limits() },
		Admin: func(operations gateway.Operations) (http.Handler, error) {
			return admin.New(admin.Config{
				Pool: pool, People: people, Volumes: volumes, Settings: live, Backups: backup.NewStore(pool),
				Logs: new(admin.LogBuffer), Logger: logger, Gateway: operations, Version: "test", Restart: func() {}, Context: ctx,
			}), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)

	call := func(token, method, path, body string) (int, map[string]any) {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		answer := map[string]any{}
		_ = json.Unmarshal(response.Body.Bytes(), &answer)
		return response.Code, answer
	}
	signIn := func(role string) string {
		t.Helper()
		status, answer := call("", http.MethodPost, "/v1/auth/login", `{"email":"`+role+`@example.invalid","password":"`+password+`","device_name":"test"}`)
		token, _ := answer["access_token"].(string)
		if token == "" {
			t.Fatalf("sign in as %s: %d %v", role, status, answer["code"])
		}
		return token
	}
	expect := func(token, method, path, body string, status int, code string) {
		t.Helper()
		got, answer := call(token, method, path, body)
		if found, _ := answer["code"].(string); got != status || (code != "" && found != code) {
			t.Errorf("%s %s = %d %q, want %d %q", method, path, got, found, status, code)
		}
	}

	owner, member := signIn("admin"), signIn("member")
	expect("", http.MethodGet, "/v1/admin/overview", "", 401, "")
	expect(member, http.MethodGet, "/v1/admin/overview", "", 404, "not_found")
	expect(member, http.MethodPost, "/v1/admin/unlock", `{"password":"`+password+`"}`, 404, "not_found")
	for _, path := range []string{"overview", "drives", "backups", "people", "settings", "uploads", "check", "logs", "events", "debug-bundle"} {
		expect(owner, http.MethodGet, "/v1/admin/"+path, "", 200, "")
	}

	// The page reads every list without checking for null.
	if _, answer := call(owner, http.MethodGet, "/v1/admin/drives", ""); answer["detected"] == nil {
		t.Error("detected is null when no new drive is connected")
	}

	pause := `{"uploads_paused":true}`
	expect(owner, http.MethodPatch, "/v1/admin/settings", pause, 403, "admin_locked")
	expect(owner, http.MethodPost, "/v1/admin/unlock", `{"password":"wrong password here"}`, 401, "")
	expect(owner, http.MethodPatch, "/v1/admin/settings", pause, 403, "admin_locked")
	expect(owner, http.MethodPost, "/v1/admin/unlock", `{"password":"`+password+`"}`, 200, "")
	expect(owner, http.MethodPatch, "/v1/admin/settings", pause, 200, "")
	if !live.Values().UploadsPaused {
		t.Error("the setting is not in effect")
	}
	expect(owner, http.MethodPatch, "/v1/admin/settings", `{"trash_retention_days":1}`, 400, "setting_invalid")
	expect(owner, http.MethodPatch, "/v1/admin/settings", `{"no_such_setting":1}`, 400, "setting_invalid")
	// The check belongs to one sign-in, not to the account.
	expect(signIn("admin"), http.MethodPatch, "/v1/admin/settings", pause, 403, "admin_locked")

	expect(owner, http.MethodPut, "/v1/admin/people/"+ids["admin"]+"/role", `{"role":"member"}`, 409, "last_admin")
	expect(owner, http.MethodPost, "/v1/admin/people/"+ids["admin"]+"/disable", `{}`, 409, "last_admin")
	expect(owner, http.MethodPut, "/v1/admin/drives/main/state", `{"state":"read_only"}`, 409, "drive_last")
	expect(owner, http.MethodPut, "/v1/admin/people/"+ids["member"]+"/role", `{"role":"admin"}`, 204, "")
	expect(member, http.MethodGet, "/v1/admin/overview", "", 200, "")
	expect(owner, http.MethodPut, "/v1/admin/people/"+ids["member"]+"/role", `{"role":"member"}`, 204, "")
	expect(member, http.MethodGet, "/v1/admin/overview", "", 404, "not_found")

	var changes int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM admin_events`).Scan(&changes); err != nil {
		t.Fatal(err)
	}
	if changes != 3 {
		t.Errorf("history has %d entries, want the 3 changes that were made", changes)
	}
}
