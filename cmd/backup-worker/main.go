package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"family-photo-cloud/internal/backup"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	if err := protectBackupReads(); err != nil {
		log.Fatalf("Could not install backup filesystem compatibility filter (%s).", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	syscall.Umask(0o077)
	pool, err := pgxpool.New(ctx, "")
	if err != nil {
		log.Fatal("Invalid backup database configuration.")
	}
	defer pool.Close()
	zone := time.UTC
	if tz := os.Getenv("TZ"); tz != "" {
		zone, err = time.LoadLocation(tz)
		if err != nil {
			log.Fatal("Invalid backup timezone.")
		}
	}
	allowSameDisk, _ := strconv.ParseBool(os.Getenv("BACKUP_ALLOW_SAME_DISK"))
	cfg := backup.Config{
		MediaRoot: "/srv/media", VolumesRoot: "/srv/volumes", BackupRoot: "/srv/backup",
		WorkRoot: "/backup-work", StatusRoot: "/backup-status",
		PasswordFile: "/run/secrets/restic-password", RcloneConfig: "/run/rclone/rclone.conf",
		ManifestRoot: "/manifests", KeyringRoot: "/run/trust/manifest-public-keyring", AuditRoot: "/audit",
		AllowSameDisk: allowSameDisk, Timezone: zone,
	}
	if err := backup.Run(ctx, pool, cfg); err != nil {
		log.Fatalf("Backup worker stopped (%s).", err)
	}
}
