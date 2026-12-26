# Encrypted backup and recovery

The normal Compose stack runs `backup-worker`. It dumps PostgreSQL while the
gateway is serving, then captures the live originals listed in that dump from
the main drive and any registered photo drives. Restic encrypts each repository
independently. The worker checks the snapshot inventory and sizes before
publishing it. It retries moves between photo drives and records originals
permanently purged during the capture so recovery keeps them out of the library.
The backup also contains signed manifests, their public-key history, and audit
exports. Upload staging, quarantine, previews, and thumbnails are rebuilt or
left empty on recovery.

## Set up both destinations

1. Run `make secrets` as the account configured by `PHOTO_UID` and `PHOTO_GID`,
   or set ownership so that account can read the key and write the private
   rclone, work, and status directories. Keep a copy of the key offline. Only
   the owner should run `make show-backup-key`, which prints the key to the
   terminal. Recovery requires the same key on either machine.
2. Set `PHOTO_BACKUP_HOST_ROOT` to the backup disk's mount point, or to a parent
   whose direct children are backup disks. On the ThinkCentre the parent can be
   `/mnt/family-backup`. Mount the disk before initial setup, and make its root
   writable by `PHOTO_UID:PHOTO_GID`. Child mount names use lowercase letters,
   digits, and hyphens. Use `PHOTO_VOLUMES_PROPAGATION=rslave` on Linux with a
   shared mount parent when disks are mounted after Compose starts. On Mac,
   share the disk with Docker Desktop and recreate the worker after changing a
   host bind mount if the disk does not appear.
3. Select the folder destination in the admin panel. The root location has an
   empty name. Each chosen location contains `family-photo-cloud`, the restic
   repository. The worker remembers the repository ID at each location. If the
   disk is unplugged, reconnect that disk and requeue the job. To start a new
   repository on a replacement disk, select a new location name. Use a separate
   filesystem from every photo drive. `BACKUP_ALLOW_SAME_DISK=true` permits
   shared-filesystem test setups.
4. Install host `rclone` and run `make connect-google-drive` as the backup owner.
   This uses the browser and writes the `gdrive` remote with `drive.file` scope
   into `BACKUP_RCLONE_CONFIG_DIR`. On a host without a browser, run
   `make connect-google-drive HEADLESS=1` from an interactive terminal. Follow
   the printed `rclone authorize` command on a trusted computer with a browser
   and paste the result into the terminal prompt. Keep that authorization out of
   chat and logs. The worker needs write access to this private directory so it
   can save refreshed tokens. Enable Google Drive in the admin panel.
5. Set `TZ` to your IANA timezone, such as `America/New_York`. Enable scheduling
   and start a backup for each destination in the admin panel. Check both job
   results and keep a successful restore drill report for each repository.

The daily schedule defaults to 03:30 local time. On startup or wake, the worker
queues the latest missed run for each enabled destination. A failure in one
repository leaves the other on its own schedule. Retention keeps 7 daily,
5 weekly, and 12 monthly snapshots by default and prunes unreferenced data.
The admin panel also controls the optional Google Drive upload limit in KiB/s.
Weekly verification reads a random 2.5% of repository data and restores the dump
and up to five random originals for SHA-256 checks. A cancellation stops the
current command. On restart, interrupted jobs show `interrupted`. Restic clears
stale locks while preserving live locks from other operations, so wait for an
active drill or a stale remote lock to expire before retrying a locked repository.

Use the panel for destination-specific failures and the last successful backup
and verification times. `folder_missing` calls for checking the disk and its
registered repository, `same_disk` calls for separate storage, and
`google_config_missing` calls for connecting the remote on the host. The
`PhotoCloudBackupStale` alert uses the latest successful scheduled or manual
backup across both destinations.

If migrating from the host backup timer, disable that timer and keep its old
repository and recovery instructions until you have checked both new restores.
The panel and restore commands select snapshots written by the Compose worker.

## Keep the recovery material off the backup host

Store the restic password, application `.env` recovery values, private manifest
signing key, standalone public key, and Tailscale state in an encrypted recovery
kit. Preserve the original authentication and encryption keys when migrating
existing accounts. Database-role passwords can be freshly generated. For the
Google destination, preserve the protected rclone config or reauthorize the
same `gdrive` remote.

Pin the public manifest key fingerprints in an independently held file. Create
or update it from the approved keyring after an approved rotation, and set
`MANIFEST_TRUST_FINGERPRINTS_FILE` to its absolute path on the recovery host.

```bash
( cd "$MANIFEST_PUBLIC_KEYRING_HOST_PATH" && sha256sum *.pem ) \
  > "$MANIFEST_TRUST_FINGERPRINTS_FILE"
chmod 600 "$MANIFEST_TRUST_FINGERPRINTS_FILE"
```

## Run an isolated restore drill

Install host `restic`, `jq`, `realpath`, and `sha256sum`, and have Docker
available. For Drive restores, install host `rclone` as well. Set the backup
root, key path, and rclone config directory to the recovery locations.

```bash
RESTORE_DESTINATION=folder make restore-drill
RESTORE_DESTINATION=folder RESTORE_FOLDER_LOCATION=usb1 make restore-drill
RESTORE_DESTINATION=gdrive make restore-drill
```

The default snapshot is the latest completed one. Set `RESTORE_SNAPSHOT` to an
ID or unambiguous prefix to drill an older snapshot. Use `RESTORE_DRILL_DIR` to
choose an empty private target with room for the restore and consolidated media.
The drill checks the archive SHA-256, restores the dump into a disposable
PostgreSQL 18 container, and checks every captured original's size and SHA-256
against the database. It authenticates the restored manifest keyring against the
independent fingerprints and verifies the stored signatures and row linkage.
Keep `restore-drill-report.txt` with the date, destination, snapshot ID, and
elapsed time. The report counts originals purged during capture separately.

## Recover into an empty serving stack

Use a stopped stack with an empty PostgreSQL directory, primary media root,
manifest and audit directories, and manifest public-keyring directory. Choose a
snapshot that includes a signed manifest. Prepare
the recovery kit and a private, disjoint staging directory with space for the
snapshot and the consolidated copy. For example:

```bash
RESTORE_DESTINATION=gdrive RESTORE_SNAPSHOT=<snapshot-id> \
  RESTORE_LIVE_DIR=/path/to/empty-staging make restore-live
```

Use `RESTORE_FOLDER_LOCATION` when recovering from a named folder. The command
initializes PostgreSQL with the normal database roles and migrations, then runs
the same inventory and manifest checks as the drill. It puts every recovered
original in the main media root, resets asset volumes to `main`, and marks other
volume records removed. Originals purged during capture stay deleted. Uploads
whose staging files are absent expire. The final media scrub must pass before
the gateway starts. The staging directory and report data remain available for
inspection. Run the normal Compose start command to bring up the backup worker
and any enabled ingress. Recheck each destination in the admin panel.
