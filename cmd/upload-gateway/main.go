package main

import (
	// The Alpine image has no zoneinfo; PHOTO_TIMEZONE needs the embedded copy.
	_ "time/tzdata"

	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"family-photo-cloud/internal/account"
	"family-photo-cloud/internal/admin"
	"family-photo-cloud/internal/auth"
	"family-photo-cloud/internal/backup"
	"family-photo-cloud/internal/gateway"
	"family-photo-cloud/internal/library"
	"family-photo-cloud/internal/settings"
	"family-photo-cloud/internal/storage"
	"family-photo-cloud/internal/upload"
	"family-photo-cloud/internal/vault"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// version is set when the image is built.
var version = "dev"

func main() {
	level := new(slog.LevelVar)
	logs := new(admin.LogBuffer)
	logger := slog.New(logs.Handler(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})))
	if err := run(logger, level, logs); err != nil {
		logger.Error("upload gateway stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger, level *slog.LevelVar, logs *admin.LogBuffer) error {
	mediaKeyPath := os.Getenv("MEDIA_KEY_FILE")
	if mediaKeyPath == "" {
		return errors.New("MEDIA_KEY_FILE is required")
	}
	mediaKey, err := vault.LoadKey(mediaKeyPath)
	if err != nil {
		return fmt.Errorf("load MEDIA_KEY_FILE: %w", err)
	}
	key, err := decodeSecretEnv("ACCESS_TOKEN_HMAC_KEY_BASE64")
	if err != nil {
		return err
	}
	loginThrottleKey, err := decodeSecretEnv("LOGIN_THROTTLE_HMAC_KEY_BASE64")
	if err != nil {
		return err
	}
	mfaEncryptionKey, err := decodeSecretEnvExact("MFA_ENCRYPTION_KEY_BASE64", 32)
	if err != nil {
		return err
	}
	refreshRetryEncryptionKey, err := decodeSecretEnvExact("REFRESH_RETRY_ENCRYPTION_KEY_BASE64", 32)
	if err != nil {
		return err
	}
	tokens, err := auth.NewAccessTokenManager(key, auth.DefaultIssuer, auth.DefaultAudience)
	if err != nil {
		return err
	}

	startupContext, cancelStartup := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelStartup()
	databaseURL := os.Getenv("DATABASE_URL")
	pool, err := pgxpool.New(startupContext, databaseURL)
	if err != nil {
		return fmt.Errorf("configure PostgreSQL: %w", err)
	}
	defer pool.Close()
	if err := pool.Ping(startupContext); err != nil {
		return fmt.Errorf("connect PostgreSQL: %w", err)
	}
	mediaRoot := envString("PHOTO_MEDIA_ROOT", "/srv/media")
	gatewayLease, err := acquireWriterLease(startupContext, pool, mediaRoot)
	if err != nil {
		return err
	}
	defer gatewayLease.Close()
	if err := checkMediaKey(startupContext, pool, mediaKey.ID()); err != nil {
		return err
	}

	maxUploadBytes, err := envInt64("TUS_MAX_UPLOAD_BYTES", 20<<30)
	if err != nil {
		return err
	}
	chunkBytes, err := envInt64("TUS_MVP_CHUNK_BYTES", 32<<20)
	if err != nil {
		return err
	}
	verificationJobs, err := envInt("VERIFICATION_WORKERS", 2)
	if err != nil {
		return err
	}
	maxConcurrentPatches, err := envInt("MAX_CONCURRENT_PATCHES", 6)
	if err != nil {
		return err
	}
	maxPatchesPerUser, err := envInt("MAX_PATCHES_PER_USER", 2)
	if err != nil {
		return err
	}
	minimumFreeBytes, err := envInt64("PHOTO_MIN_FREE_BYTES", 200<<30)
	if err != nil {
		return err
	}
	reconcileInterval, err := envDurationStrict("RECONCILE_INTERVAL", time.Minute)
	if err != nil {
		return err
	}
	verificationLease, err := envDurationStrict("VERIFICATION_LEASE", 10*time.Minute)
	if err != nil {
		return err
	}
	maxActiveUploadSessions, err := envInt("MAX_ACTIVE_UPLOAD_SESSIONS", 200)
	if err != nil {
		return err
	}
	uploadCreateWindow, err := envDurationStrict("UPLOAD_SESSION_CREATE_WINDOW", time.Minute)
	if err != nil {
		return err
	}
	maxUploadCreatesPerWindow, err := envInt("MAX_UPLOAD_SESSION_CREATES_PER_WINDOW", 30)
	if err != nil {
		return err
	}
	globalLoginRate, err := envFloat("GLOBAL_LOGIN_RATE_PER_SECOND", 1)
	if err != nil {
		return err
	}
	globalLoginBurst, err := envInt("GLOBAL_LOGIN_BURST", 20)
	if err != nil {
		return err
	}
	repository := upload.NewPostgresRepository(pool)
	photoTimezone := time.Local
	if name := os.Getenv("PHOTO_TIMEZONE"); name != "" {
		if photoTimezone, err = time.LoadLocation(name); err != nil {
			return fmt.Errorf("PHOTO_TIMEZONE: %w", err)
		}
	}
	live, err := settings.Load(startupContext, pool, settings.Defaults(minimumFreeBytes, maxConcurrentPatches, maxPatchesPerUser), func(values settings.Values) {
		level.Set(slog.LevelInfo)
		if values.DebugLog {
			level.Set(slog.LevelDebug)
		}
	})
	if err != nil {
		return err
	}
	drives := storage.NewPostgresStore(pool)
	allowSameDisk, _ := strconv.ParseBool(os.Getenv("PHOTO_VOLUMES_ALLOW_SAME_DISK"))
	volumes, err := storage.Open(startupContext, storage.Config{
		MainRoot:      mediaRoot,
		VolumesRoot:   envString("PHOTO_VOLUMES_ROOT", "/srv/volumes"),
		Store:         drives,
		Policy:        func() storage.Policy { return live.Values().Policy() },
		AllowSameDisk: allowSameDisk,
	})
	if err != nil {
		return err
	}
	if err := volumes.ClearIncoming(); err != nil {
		return fmt.Errorf("clear unfinished copies: %w", err)
	}
	people, err := adminPool(startupContext, databaseURL)
	if err != nil {
		return err
	}
	if people != nil {
		defer people.Close()
	}
	background, stopBackground := context.WithCancel(context.Background())
	defer stopBackground()
	restart := make(chan struct{}, 1)
	var panel func(gateway.Operations) (http.Handler, error)
	if people != nil {
		panel = func(operations gateway.Operations) (http.Handler, error) {
			return admin.New(admin.Config{
				Pool:     pool,
				People:   account.NewAdminRepository(people),
				Volumes:  volumes,
				Settings: live,
				Backups:  backup.NewStore(pool),
				Logs:     logs,
				Logger:   logger,
				Gateway:  operations,
				Version:  version,
				Context:  background,
				Restart: func() {
					select {
					case restart <- struct{}{}:
					default:
					}
				},
			}), nil
		}
	}
	application, err := gateway.New(gateway.Config{
		Repository:                repository,
		Accounts:                  account.NewPostgresRepository(pool),
		Tokens:                    tokens,
		MediaRoot:                 mediaRoot,
		MaxUploadBytes:            maxUploadBytes,
		ChunkBytes:                chunkBytes,
		VerificationJobs:          verificationJobs,
		MaxConcurrentPatches:      maxConcurrentPatches,
		MaxPatchesPerUser:         maxPatchesPerUser,
		MinimumFreeBytes:          minimumFreeBytes,
		ReconcileInterval:         reconcileInterval,
		VerificationLease:         verificationLease,
		MaxActiveUploadSessions:   maxActiveUploadSessions,
		UploadSessionCreateWindow: uploadCreateWindow,
		MaxUploadCreatesPerWindow: maxUploadCreatesPerWindow,
		LoginThrottleHMACKey:      loginThrottleKey,
		GlobalLoginRatePerSecond:  globalLoginRate,
		GlobalLoginBurst:          globalLoginBurst,
		MFAEncryptionKey:          mfaEncryptionKey,
		RefreshRetryEncryptionKey: refreshRetryEncryptionKey,
		CanonicalHost:             os.Getenv("CANONICAL_HOST"),
		Library:                   library.NewPostgresStore(pool),
		MediaKey:                  mediaKey,
		PhotoTimezone:             photoTimezone,
		Volumes:                   volumes,
		Moves:                     drives,
		Balancing:                 func() storage.BalancerSettings { return live.Values().Balancer() },
		Limits:                    func() gateway.Limits { return live.Values().Limits() },
		Admin:                     panel,
		Logger:                    logger,
	})
	if err != nil {
		return err
	}
	defer application.Close()

	readTimeout, err := envDurationStrict("HTTP_READ_TIMEOUT", 20*time.Minute)
	if err != nil {
		return err
	}
	writeTimeout, err := envDurationStrict("HTTP_WRITE_TIMEOUT", 30*time.Minute)
	if err != nil {
		return err
	}
	idleTimeout, err := envDurationStrict("HTTP_IDLE_TIMEOUT", 2*time.Minute)
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr:              envString("HTTP_ADDR", "127.0.0.1:8080"),
		Handler:           application,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    64 << 10,
	}
	serverErrors := make(chan error, 1)
	go func() {
		logger.Info("upload gateway listening", "address", server.Addr)
		serverErrors <- server.ListenAndServe()
	}()

	signals, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()
	shutdown := func() error {
		shutdownContext, cancelShutdown := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelShutdown()
		if err := server.Shutdown(shutdownContext); err != nil {
			return fmt.Errorf("graceful shutdown: %w", err)
		}
		return nil
	}
	select {
	case <-signals.Done():
		return shutdown()
	case <-restart:
		logger.Info("restarting on request of an admin")
		return shutdown()
	case err := <-gatewayLease.Lost():
		shutdownContext, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelShutdown()
		_ = server.Shutdown(shutdownContext)
		return err
	case err := <-serverErrors:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

type mediaKeyDB interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

func checkMediaKey(ctx context.Context, db mediaKeyDB, id string) error {
	if _, err := db.Exec(ctx, `INSERT INTO media_key_id (key_id) VALUES ($1) ON CONFLICT (singleton) DO NOTHING`, id); err != nil {
		return fmt.Errorf("register media key ID: %w", err)
	}
	var recorded string
	if err := db.QueryRow(ctx, `SELECT key_id FROM media_key_id WHERE singleton`).Scan(&recorded); err != nil {
		return fmt.Errorf("read media key ID: %w", err)
	}
	if recorded != id {
		return errors.New("MEDIA_KEY_FILE does not match the database media key ID")
	}
	return nil
}

// adminPool connects as the account administration role. Without its password
// the gateway runs without the admin panel.
func adminPool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	password := os.Getenv("ADMIN_DB_PASSWORD")
	if password == "" {
		return nil, nil
	}
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("configure PostgreSQL for the admin panel: %w", err)
	}
	config.ConnConfig.User, config.ConnConfig.Password = "photo_cloud_admin", password
	config.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("connect PostgreSQL for the admin panel: %w", err)
	}
	return pool, nil
}

func decodeSecretEnv(name string) ([]byte, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return nil, fmt.Errorf("%s is required", name)
	}
	key, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("%s must be standard base64", name)
	}
	if len(key) < 32 {
		return nil, fmt.Errorf("decoded %s must contain at least 32 bytes", name)
	}
	return key, nil
}

func decodeSecretEnvExact(name string, size int) ([]byte, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return nil, fmt.Errorf("%s is required", name)
	}
	key, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("%s must be standard base64", name)
	}
	if len(key) != size {
		return nil, fmt.Errorf("decoded %s must contain exactly %d bytes", name, size)
	}
	return key, nil
}

func envString(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func envInt64(name string, fallback int64) (int64, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return parsed, nil
}

func envInt(name string, fallback int) (int, error) {
	value, err := envInt64(name, int64(fallback))
	if err != nil {
		return 0, err
	}
	if value > math.MaxInt {
		return 0, fmt.Errorf("%s exceeds the maximum supported integer", name)
	}
	return int(value), nil
}

func envFloat(name string, fallback float64) (float64, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s must be a positive number", name)
	}
	return parsed, nil
}

func envDurationStrict(name string, fallback time.Duration) (time.Duration, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s must be a positive Go duration", name)
	}
	return parsed, nil
}
