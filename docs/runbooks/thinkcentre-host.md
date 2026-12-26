# ThinkCentre: from bare server to the family library

Use this in order on a dedicated x86_64 Lenovo ThinkCentre Tiny, SFF or Tower.
The system SSD holds Ubuntu, Docker and PostgreSQL. The encrypted main media
disk needs space for the library, a full recovery staging copy and the
configured 200 GiB free-space floor. Check the model's bays, connectors and
power before buying. Set BIOS **Power on after AC loss** and keep each disk's
recovery passphrase offline with the owner.

## 1. Install and secure Linux

Install Ubuntu Server **24.04 LTS**, a named operator account, SSH, and a reserved
DHCP address. In guided storage select **Use an entire disk**, **Set up this
disk as an LVM group** and **Encrypt the LVM group with LUKS** (LUKS2).
Use a strong recovery passphrase, kept offline with the owner. Root and all
data volumes must be inside LUKS; only the EFI and boot partitions remain
unencrypted. Put swap inside the encrypted LVM group or use a swapfile on the
encrypted root. Enable TPM 2.0 and Secure Boot in UEFI before installation.

From the operator's SSH session, after verifying public-key login in a second
terminal (keep the first open), run:

```bash
sudo apt-get update
sudo apt-get upgrade
sudo apt-get install unattended-upgrades openssh-server ufw chrony ca-certificates curl git make restic rclone smartmontools cryptsetup parted jq nano openssl e2fsprogs util-linux python3
sudo dpkg-reconfigure -plow unattended-upgrades
sudo install -m 0644 /dev/stdin /etc/ssh/sshd_config.d/00-family-photo.conf <<'EOF'
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin no
EOF
sudo sshd -t
sudo systemctl reload ssh
read -r -p 'Management LAN CIDR (your actual LAN subnet): ' LAN_CIDR
sudo ufw default deny incoming
sudo ufw default allow outgoing
sudo ufw allow from "$LAN_CIDR" to any port 22 proto tcp
sudo ufw allow 41641/udp
sudo ufw enable
sudo systemctl enable --now chrony
chronyc tracking
sudo systemctl mask sleep.target suspend.target hibernate.target hybrid-sleep.target
```

Do not forward SSH or the database from the router. Docker-published ports can
bypass ufw; this deployment publishes only the Tailscale peer UDP port to all
interfaces. The database and operator dashboards keep their loopback bindings.

### Enable unattended SSD unlock

At the physical console, reboot after the upgrades above and verify the
installer passphrase works. On Ubuntu 24.04, the default initramfs-tools
does not handle systemd's TPM2 crypttab option. Switch to dracut from the
Ubuntu repositories; review the removal of initramfs-tools.

```bash
lsblk -o NAME,TYPE,FSTYPE,UUID,MOUNTPOINTS
swapon --show
sudo cat /etc/crypttab
read -r -p 'LUKS partition of the system SSD (/dev/disk/by-uuid/…): ' SYSTEM_LUKS
sudo cryptsetup isLuks --type luks2 "$SYSTEM_LUKS" || exit 1
sudo cryptsetup open --type luks2 --test-passphrase "$SYSTEM_LUKS" || exit 1
sudo apt-get install dracut tpm2-tools || exit 1
sudo systemd-cryptenroll --tpm2-device=list
sudo systemd-cryptenroll --tpm2-device=auto --tpm2-pcrs=7 "$SYSTEM_LUKS" || exit 1
sudoedit /etc/crypttab
```

Verify root and any swap have LUKS ancestry (for a swapfile check its
containing filesystem). In crypttab, preserve the installer root mapping
name and UUID, keep the third field `none`, and append `tpm2-device=auto`
to its options (for example, `luks,tpm2-device=auto`).

```bash
sudo tee /etc/dracut.conf.d/tpm2.conf >/dev/null <<'EOF'
hostonly="yes"
add_dracutmodules+=" systemd crypt lvm tpm2-tss "
EOF
sudo dracut --force --regenerate-all || exit 1
sudo update-grub || exit 1
sudo lsinitrd -m "/boot/initrd.img-$(uname -r)"
sudo lsinitrd -f /etc/crypttab "/boot/initrd.img-$(uname -r)"
```

Confirm the image includes the crypt, lvm and tpm2-tss modules and the edited
root crypttab entry. Run `sudo reboot` and confirm SSH is reachable without
a passphrase. If TPM unlock fails after a firmware or Secure Boot change,
enter the SSD recovery passphrase at the console. After verifying the change
was intended, set `SYSTEM_LUKS` again to the same LUKS partition and re-enroll:

```bash
sudo systemd-cryptenroll --wipe-slot=tpm2 --tpm2-device=auto --tpm2-pcrs=7 "$SYSTEM_LUKS" || exit 1
sudo dracut --force --regenerate-all || exit 1
sudo update-grub || exit 1
sudo reboot
```

Keep the passphrase slot. TPM unlock protects a disk removed from the host,
not a running or stolen computer that can boot itself. For protection against
that unattended boot, skip TPM enrollment and type the passphrase at each
boot; if already enrolled, remove the TPM slot and crypttab option, rebuild
the initramfs and test passphrase-only boot. See
[systemd-cryptenroll](https://manpages.ubuntu.com/manpages/noble/man1/systemd-cryptenroll.1.html)
and [dracut](https://manpages.ubuntu.com/manpages/noble/man8/dracut.8.html).

## 2. Install Docker Engine and Compose

Use [Docker's apt repository](https://docs.docker.com/engine/install/ubuntu/),
not the distribution's `docker.io` or legacy `docker-compose` package. These
commands support Ubuntu 24.04 and Debian 12 by selecting the repository OS:

```bash
. /etc/os-release
case "$ID" in ubuntu|debian) ;; *) echo 'Use Ubuntu or Debian'; exit 1 ;; esac
sudo install -m 0755 -d /etc/apt/keyrings
sudo curl -fsSL "https://download.docker.com/linux/$ID/gpg" -o /etc/apt/keyrings/docker.asc
sudo chmod a+r /etc/apt/keyrings/docker.asc
printf 'Types: deb\nURIs: https://download.docker.com/linux/%s\nSuites: %s\nComponents: stable\nSigned-By: /etc/apt/keyrings/docker.asc\nArchitectures: %s\n' \
  "$ID" "${UBUNTU_CODENAME:-$VERSION_CODENAME}" "$(dpkg --print-architecture)" \
  | sudo tee /etc/apt/sources.list.d/docker.sources >/dev/null
sudo apt-get update
sudo apt-get install docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
sudo systemctl enable --now docker
sudo usermod -aG docker "$USER"
```

Log out and in again; `docker compose version` and `docker info` must succeed.
Membership of the docker group grants root-equivalent access. Do not install a
second host Tailscale daemon on UDP 41641; this repo runs it in a container.

## 3. Prepare the HDD (erases the selected disk)

Identify the empty HDD by **model, serial and size**, never by an assumed `/dev/sdb`.
The following formatting is destructive. Stop if the displayed disk contains
anything you need. Use its stable `/dev/disk/by-id/…` path, without `-part1`:

```bash
lsblk -o NAME,SIZE,MODEL,SERIAL,FSTYPE,MOUNTPOINTS
ls -l /dev/disk/by-id/
read -r -p 'Stable by-id path of the EMPTY media HDD: ' MEDIA_DISK
lsblk -o NAME,SIZE,MODEL,SERIAL,FSTYPE,MOUNTPOINTS "$MEDIA_DISK"
read -r -p 'Type ERASE to format that disk: ' CONFIRM
test "$CONFIRM" = ERASE || exit 1
sudo parted --script "$MEDIA_DISK" mklabel gpt mkpart primary 1MiB 100%
sudo udevadm settle
MEDIA_PART="${MEDIA_DISK}-part1"
# Enter a strong recovery passphrase; keep it offline with the owner.
sudo cryptsetup luksFormat --type luks2 "$MEDIA_PART"
sudo install -d -o root -g root -m 0700 /etc/cryptsetup-keys.d
sudo test ! -e /etc/cryptsetup-keys.d/family-photo-media.key || exit 1
sudo sh -c 'umask 077; dd if=/dev/urandom of=/etc/cryptsetup-keys.d/family-photo-media.key bs=64 count=1 status=none'
sudo chmod 0600 /etc/cryptsetup-keys.d/family-photo-media.key
# Adds the SSD key as another slot; keeps the recovery passphrase slot.
sudo cryptsetup luksAddKey "$MEDIA_PART" /etc/cryptsetup-keys.d/family-photo-media.key
sudo cryptsetup open --key-file /etc/cryptsetup-keys.d/family-photo-media.key "$MEDIA_PART" family-photo-media
sudo mkfs.ext4 -L family-photo-media /dev/mapper/family-photo-media
LUKS_UUID=$(sudo blkid -s UUID -o value "$MEDIA_PART")
MEDIA_UUID=$(sudo blkid -s UUID -o value /dev/mapper/family-photo-media)
printf 'family-photo-media UUID=%s /etc/cryptsetup-keys.d/family-photo-media.key luks,nofail,x-systemd.device-timeout=15s\n' "$LUKS_UUID" | sudo tee -a /etc/crypttab
sudo mkdir -p /srv/family-photo
printf '/dev/mapper/family-photo-media /srv/family-photo ext4 defaults,nofail,x-systemd.device-timeout=15s 0 2\n' | sudo tee -a /etc/fstab
sudo systemctl daemon-reload
sudo mount /srv/family-photo
sudo install -d -o "$(id -u)" -g "$(id -g)" -m 0700 /srv/family-photo/media
findmnt /srv/family-photo
```

Run the append commands once; inspect `/etc/crypttab` and `/etc/fstab` for
duplicates before repeating. The crypttab UUID identifies LUKS; fstab uses its
mapper device. Save `MEDIA_UUID`, the **ext4 UUID inside LUKS**, for preflight.
Keep ext4's `lost+found` at the mount root; the media subdirectory must be empty
for recovery. `nofail` lets Linux boot for SSH repair when the HDD is missing;
the Docker boot gate below still refuses to serve without the checked mount.
Preflight requires the actual mountpoint, ext4 UUID, active LUKS ancestry, free
space and `PHOTO_MEDIA_HOST_ROOT` below that mount. It never unlocks a disk.

Test unattended unlock after a power cycle. The HDD keyfile, database, media
key and restic password on the LUKS2-encrypted SSD are protected at rest.
Never copy disk unlock keys into the unencrypted boot partition or initramfs;
check rebuilt images with `lsinitrd` after kernel updates.

## 4. Install this repository and configure the host

Use the owner's repository URL and reviewed revision containing these files:

```bash
read -r -p 'Repository clone URL: ' REPO_URL
sudo install -d -o "$USER" -g "$(id -gn)" /opt/family-photo-cloud
git clone "$REPO_URL" /opt/family-photo-cloud
cd /opt/family-photo-cloud
make env
make secrets
id -u
id -g
sudo blkid /dev/mapper/family-photo-media
nano .env
```

Set these values; use the numeric UID/GID printed above and actual filesystem UUID:

```dotenv
COMPOSE_FILE=compose.yaml:compose.linux-host.yaml
PHOTO_UID=1000
PHOTO_GID=1000
PHOTO_MEDIA_HOST_ROOT=/srv/family-photo/media
PHOTO_MEDIA_MOUNT=/srv/family-photo
PHOTO_MEDIA_DEVICE_UUID=REPLACE_WITH_EXT4_UUID
PHOTO_MEDIA_MIN_FREE_GIB=200
PHOTO_VOLUMES_HOST_ROOT=/mnt/family-photos
PHOTO_VOLUMES_PROPAGATION=rslave
PHOTO_BACKUP_HOST_ROOT=/mnt/family-backup
PHOTO_MIN_FREE_BYTES=214748364800
RESTORE_LIVE_DIR=/srv/family-photo/recovery-stage
```

Keep `COMPOSE_PROJECT_NAME=family-photo-cloud` on this dedicated production host.
Use paths without spaces in `.env` (also read by systemd). Set `PHOTO_TIMEZONE`
for files without a capture offset. `.data/postgres` remains on the SSD. Leave
the media, manifests, audit and public-keyring destinations empty for migration.

```bash
chmod 600 .env
# Docker must not auto-create this writable bind directory as root.
(
  source scripts/lib/load-env.sh
  load_dotenv .env
  sudo install -d -o "$PHOTO_UID" -g "$PHOTO_GID" -m 0700 "${INTEGRITY_REPORT_DIR:-.data/integrity-reports}"
)
sudo make add-drive DRIVE_ARGS=--prepare
sudo make host-preflight
make config
```

**Make the manual check a boot gate.** Compose has `restart: unless-stopped`;
preflight alone does not prevent Docker restarting the gateway over an absent
disk. On this dedicated server, gate Docker itself before it starts containers:

```bash
sudo mkdir -p /etc/systemd/system/docker.service.d
sudo tee /etc/systemd/system/docker.service.d/family-photo-media.conf >/dev/null <<'EOF'
[Unit]
RequiresMountsFor=/srv/family-photo
RequiresMountsFor=/mnt/family-photos /mnt/family-backup

[Service]
ExecStartPre=/usr/bin/make -C /opt/family-photo-cloud host-preflight PREFLIGHT_ARGS=--startup
EOF
sudo systemctl daemon-reload
```

This gates all Docker workloads on the dedicated host. The encrypted main disk
and both shared parent mounts must be ready. An absent optional drive is
allowed at startup when its underlying directory is protected. Manual
preflight checks every configured drive and tests writing and hard links as
the application user. Before handoff, test a normal reboot and a planned boot
with one optional drive disconnected. Use `journalctl -u docker -b` to inspect
the gate. If the main drive goes offline during operation, stop the stack and
restore the mount before restarting Docker.

### Add a photo or backup drive

A 2 TB SSD is a practical starting size for extra photos. Use a second
physical disk for backups so one disk failure cannot take both copies. For USB,
use a reliable USB 3 cable and enclosure with adequate power, cooling and
SMART pass-through. If the drive disappears at idle, check `journalctl -k` for
resets, then check power, cable and enclosure sleep settings. Check `lsusb -t`
for UAS and consider a per-device fallback only for a confirmed bridge issue.

Plug in the drive and run from the repository:

```bash
sudo make add-drive DRIVE_ARGS=--dry-run
sudo make add-drive
sudo make host-preflight
```

Choose `photos` or `backup` and a name such as `ssd1` or `backup1`. Formatting
erases the selected device, requires typing its serial or device name and
creates ext4 inside LUKS2. The tool displays a recovery passphrase once and
requires typing it back before formatting. Keep it offline; moving the drive
to another computer requires it. The host uses a root-only keyfile on the SSD
for automatic unlock. Plain ext4/XFS is refused unless explicitly erased and
reformatted; existing ext4/XFS inside LUKS2 is preserved.
A named drive mounts by inner filesystem UUID below its role's parent.
While it is absent, the application user cannot write to its mount point.
SMART checks are enabled when supported.

For photos, open **Admin → Drives** and choose **Use this drive**. For backup,
configure the named location and verify a test backup and restore. See the
[backup and restore runbook](backup-restore.md). For an existing deployment,
recreate the affected services once after introducing the shared parent bind
mounts and `rslave` settings. Subsequent child mounts can appear without that
recreation.

## 5. Freeze the Mac and move the library

Before the move, drain any extra Mac photo drives in **Admin → Drives** and check
that the main drive can hold the library, or prepare and test a multi-drive
restore with [backup and restore](backup-restore.md). Attach optional Linux
drives after the restore. When moving an existing Linux photo drive, keep its
name, marker and numeric service UID/GID.

Use an encrypted backup destination reachable by both hosts. A local USB
repository is fastest for this move. Follow [backup setup](backup-restore.md#set-up-both-destinations)
to configure the folder or Google Drive destination on the Mac.
Do not copy `.data/postgres` from arm64 to x86_64. Recovery uses `pg_dump` and
`pg_restore`, with this repo's bootstrap/migration/grant path.

On the **Mac**, ask family members to pause uploads and library changes for the
move, then let in-progress uploads finish. Pause the daily backup schedule in
the admin panel and disable any host integrity timer. Record the current
revision, user count, live asset count, and a sample original's SHA-256.
Keep the gateway and PostgreSQL up for the final backup.

```bash
git rev-parse HEAD
make list-users
docker compose exec -T postgres psql -U photo_cloud -d photo_cloud -At -c 'SELECT count(*) FROM assets WHERE deleted_at IS NULL'
make integrity-cycle
docker compose exec -T postgres psql -U photo_cloud -d photo_cloud -At -c "SELECT id, original_filename, encode(content_sha256,'hex') FROM assets WHERE deleted_at IS NULL ORDER BY id LIMIT 1"
```

For the new repository, create independent trust fingerprints now, before the
first backup. Set `MANIFEST_TRUST_FINGERPRINTS_FILE` in `.env` to a protected
absolute path outside the repository and restore stage, then run:

```bash
(
  source scripts/lib/load-env.sh
  load_dotenv .env
  (cd "${MANIFEST_PUBLIC_KEYRING_HOST_PATH:-./.data/secrets/manifest-public-keyring}" && sha256sum *.pem) \
    > "${MANIFEST_TRUST_FINGERPRINTS_FILE:?set a protected absolute path}"
  chmod 600 "$MANIFEST_TRUST_FINGERPRINTS_FILE"
)
```

Keep an offline copy. For an existing repository retain its independently
trusted fingerprints. Export audit evidence, then start a manual backup in the
admin panel and wait for it to succeed.

```bash
docker compose --profile audit build audit-export
make audit-export
```

Stop Tailscale, the gateway, and the worker. Run a drill for the latest completed
snapshot on the chosen destination. Add `RESTORE_FOLDER_LOCATION` for a named
folder, or set `RESTORE_DESTINATION=gdrive` for Google Drive. Record the snapshot
ID from the drill report, then stop the rest of the Mac stack.

```bash
docker compose --profile tailnet stop tailscale
docker compose --profile gateway stop upload-gateway backup-worker
RESTORE_DESTINATION=folder RESTORE_SNAPSHOT=latest make restore-drill
docker compose --profile gateway --profile tailnet down
```

Use the repo's configured DB/user if changed from `photo_cloud`. Do not run
`tailnet-up` on the Mac again during or after the move. Keep its stopped disk
intact until the ThinkCentre is proven; never operate both with the same node
state.

The restic snapshot contains the dump, live originals, manifests, audit exports,
and public keyring. After stopping the Mac, make a separate protected recovery
kit on an encrypted removable disk for the application's secrets, signing keys,
trust fingerprints, and Tailscale state. Keep the independent fingerprint file
outside restic and outside the restore staging directory.

Transfer over **SSH on the LAN**, after checking the server's SSH host-key
fingerprint at its console. On the ThinkCentre, create a private incoming
directory (run as its named operator, not root):

```bash
cd /opt/family-photo-cloud
test ! -e .migration-secrets || exit 1
install -d -m 0700 .migration-secrets
```

On the stopped Mac, make temporary copies only on an **encrypted** removable
volume, then stream them to that incoming directory. `.env.reference` is secret;
use it locally to edit the Linux configuration, never print it or paste it into
chat. The command copies the configured signing paths, password and trust file,
plus stopped Tailscale state; it does not copy PostgreSQL:

```bash
(
  set -euo pipefail
  umask 077
  source scripts/lib/load-env.sh
  load_dotenv .env
  read -r -p 'Mounted encrypted transfer volume directory: ' TRANSFER_ROOT
  TRANSFER_DIR=$(mktemp -d "$TRANSFER_ROOT/fpc-move.XXXXXX")
  trap 'rm -rf -- "$TRANSFER_DIR"' EXIT
  cp .env "$TRANSFER_DIR/.env.reference"
  cp "${MANIFEST_KEY_HOST_PATH:-.data/secrets/manifest-ed25519.pem}" "$TRANSFER_DIR/signing-private.pem"
  cp "${MANIFEST_PUBLIC_KEY_HOST_PATH:-.data/secrets/manifest-ed25519-public.pem}" "$TRANSFER_DIR/signing-public.pem"
  cp "${BACKUP_PASSWORD_HOST_PATH:-.data/secrets/restic-password}" "$TRANSFER_DIR/restic-password"
  cp "${MANIFEST_TRUST_FINGERPRINTS_FILE:?set MANIFEST_TRUST_FINGERPRINTS_FILE}" "$TRANSFER_DIR/manifest-trust.sha256"
  cp -R .data/tailscale "$TRANSFER_DIR/tailscale"
  chmod -R u+rwX,go-rwx "$TRANSFER_DIR"
  read -r -p 'ThinkCentre operator@LAN-address: ' SSH_DEST
  tar -C "$TRANSFER_DIR" -cf - . | ssh "$SSH_DEST" \
    'umask 077; cd /opt/family-photo-cloud/.migration-secrets && tar -xf - && chmod -R u+rwX,go-rwx .'
)
```

On the **ThinkCentre**, use a code revision compatible with the snapshot and
keep its new database role passwords. Edit its `.env` locally to preserve the
Mac's exact `ACCESS_TOKEN_HMAC_KEY_BASE64`,
`LOGIN_THROTTLE_HMAC_KEY_BASE64`, `MFA_ENCRYPTION_KEY_BASE64`,
`REFRESH_RETRY_ENCRYPTION_KEY_BASE64`, `MANIFEST_SIGNING_KEY_ID`,
`TAILSCALE_HOSTNAME` and `CANONICAL_HOST`. Keep the Linux paths and mode 0600.

Copy the private signing key and standalone public key into the configured
`MANIFEST_KEY_HOST_PATH`/`MANIFEST_PUBLIC_KEY_HOST_PATH`. Copy the **contents**
of the stopped Mac's `.data/tailscale` into `/opt/family-photo-cloud/.data/tailscale`.
Keep state owned by `PHOTO_UID:PHOTO_GID`, directory mode 0700 and private key
mode 0600. Leave the **public-keyring destination empty**: restore-live restores
it from restic and checks it against the separately transferred fingerprints.
Set `BACKUP_PASSWORD_HOST_PATH` and `MANIFEST_TRUST_FINGERPRINTS_FILE` to protected
paths outside the restore stage. For a USB repository, set
`PHOTO_BACKUP_HOST_ROOT` to the ThinkCentre mount or its configured parent and
choose the same `RESTORE_FOLDER_LOCATION`. For Google Drive, connect the same
remote on the ThinkCentre and select `RESTORE_DESTINATION=gdrive`. Set the
recorded `RESTORE_SNAPSHOT` ID in `.env`. With the default signing paths:

```bash
(
  set -euo pipefail
  source scripts/lib/load-env.sh
  load_dotenv .env
  sudo install -d -o "$PHOTO_UID" -g "$PHOTO_GID" -m 0700 .data/secrets
  sudo install -o "$PHOTO_UID" -g "$PHOTO_GID" -m 0600 .migration-secrets/signing-private.pem "${MANIFEST_KEY_HOST_PATH:-.data/secrets/manifest-ed25519.pem}"
  sudo install -o "$PHOTO_UID" -g "$PHOTO_GID" -m 0600 .migration-secrets/signing-public.pem "${MANIFEST_PUBLIC_KEY_HOST_PATH:-.data/secrets/manifest-ed25519-public.pem}"
  sudo install -o "$PHOTO_UID" -g "$PHOTO_GID" -m 0600 .migration-secrets/restic-password "${BACKUP_PASSWORD_HOST_PATH:-.data/secrets/restic-password}"
  sudo install -m 0600 .migration-secrets/manifest-trust.sha256 "${MANIFEST_TRUST_FINGERPRINTS_FILE:?set destination path}"
  test ! -e .data/tailscale
  sudo cp -R .migration-secrets/tailscale .data/tailscale
  sudo chown -R "$PHOTO_UID:$PHOTO_GID" .data/tailscale
  sudo find .data/tailscale -type d -exec chmod 0700 {} +
  sudo find .data/tailscale -type f -exec chmod 0600 {} +
)
```

Create protected parent directories first for any custom paths. The worker
reads the password as `PHOTO_UID:PHOTO_GID`. Run restores and drills with
`sudo make` when the trust file is root-owned. After restore and phone checks pass,
delete the ThinkCentre's temporary copies with
`sudo rm -rf -- /opt/family-photo-cloud/.migration-secrets`; keep only the
intended runtime files and offline recovery kit. Never restart the Mac node.

**Keep offline for disaster recovery**, encrypted and separate from the server
and restic repository, in addition to the restic password:

| Item | If it is lost or replaced |
| --- | --- |
| `MFA_ENCRYPTION_KEY_BASE64` | Existing encrypted TOTP secrets cannot be decrypted; enrolled users cannot use their stored TOTP enrollment. Keep users' MFA recovery codes separately. See `internal/account/mfa.go` and `mfa_http.go`. |
| `ACCESS_TOKEN_HMAC_KEY_BASE64` | Existing access JWTs fail verification and must be renewed. Refresh-session hashes and Shortcut upload-key hashes are independent of this key; see `internal/auth/access_token.go`, `internal/account/http_api.go`, `upload_keys.go`. |
| `REFRESH_RETRY_ENCRYPTION_KEY_BASE64` | Stored successor refresh tokens from lost-response retries cannot be decrypted; affected devices may need to sign in again. It does not encrypt all refresh-session rows (`internal/account/http_api.go`). |
| `LOGIN_THROTTLE_HMAC_KEY_BASE64` | Persisted login-throttle identifiers no longer match; rate-limit history continuity is lost (`internal/account/http_api.go`). Preserve it on a move; a replacement does not decrypt user data. |
| Private signing PEM + `MANIFEST_SIGNING_KEY_ID`, public-key history and independently held trust fingerprints | Old signatures remain verifiable with their public keys. Losing the private key prevents signing under that identity; rotate deliberately, retain old public keys/trust, and keep the manifest history's backed-up DB/files (`cmd/manifest/main.go`). |
| LUKS recovery passphrase of every disk (optionally a header backup kept securely) | Without any working key slot/unlock key, that disk cannot be decrypted. Do not rely solely on the SSD keyfile. |

Keep the raw Shortcut upload key on the phone or in its secure password store.
If lost, issue a replacement and update the Shortcut.

Preserve the stopped Tailscale state to keep the same node and HTTPS name. If
the state is lost, authorize a new node, retire the old one in the admin console
and update bookmarks and Shortcuts as needed.

```bash
cd /opt/family-photo-cloud
sudo make host-preflight
make config
sudo make restore-live
```

Recovery requires a stopped stack, empty destination directories and the
independent recovery kit. It restores PostgreSQL, checks the hashes of every
live original and verifies every signed manifest before starting the gateway.
Look for `PASS live restore`. On failure it retains staging and partial data
for diagnosis. Use fresh empty destinations for a retry. Keep the plaintext
staging dump on encrypted storage and clear the recovery-stage directory after
acceptance.

For a **new empty library**, skip recovery. With the default key path and no
existing key, create it once, then start the gateway and provision each parent:

```bash
install -d -m 0700 .data/secrets
test ! -e .data/secrets/manifest-ed25519.pem && (umask 077; openssl genpkey -algorithm ED25519 -out .data/secrets/manifest-ed25519.pem)
make gateway-up
read -r -p 'Parent account email: ' PARENT_EMAIL
make create-user EMAIL="$PARENT_EMAIL"
make integrity-cycle
```

Set a stable `MANIFEST_SIGNING_KEY_ID` in `.env` first; keep the private key in
the recovery kit. See [integrity-manifest](integrity-manifest.md). Do not run
these fresh-install steps before a move.

## 6. Start private access and check the move

For a transferred identity leave `TAILSCALE_AUTHKEY` blank; its existing state
is sufficient. For a new node use the one-time key and DNS/HTTPS setup in
[tailnet-family](tailnet-family.md). Then:

```bash
sudo make host-preflight
make tailnet-up
docker compose --profile tailnet exec -T tailscale tailscale --socket=/tmp/tailscaled.sock status
read -r -p 'Phone tailnet name or 100.x address: ' PHONE_PEER
docker compose --profile tailnet exec -T tailscale tailscale --socket=/tmp/tailscaled.sock ping "$PHONE_PEER"
sudo make integrity-cycle
make list-users
docker compose exec -T postgres psql -U photo_cloud -d photo_cloud -At -c 'SELECT count(*) FROM assets WHERE deleted_at IS NULL'
```

Compare account and live asset counts with the Mac. From a phone on Wi-Fi and
cellular, sign in, open `/app/`, play a video and download an original. Compare
its SHA-256 with the Mac's record. Disable **key expiry** on the server node.
If Tailscale relies on DERP, check outbound UDP, DNS and HTTPS. If forwarding
is needed, reserve the LAN address and forward UDP 41641 only. See
[Tailscale's connection types](https://tailscale.com/docs/reference/connection-types).

## 7. Off-site backups and schedules

Enable the backup schedule in the admin panel after completing
[destination setup and the first restore drill](backup-restore.md#set-up-both-destinations).
Keep the restic password and manifest fingerprints offline. Install the host
timers for integrity checks and session maintenance:

```bash
sudo make install-systemd
sudo systemctl enable --now family-photo-cloud-integrity.timer family-photo-cloud-session-maintenance.timer
systemctl list-timers 'family-photo-cloud-*'
sudo journalctl -u family-photo-cloud-integrity.service -u family-photo-cloud-session-maintenance.service --since yesterday
```

The backup worker defaults to 03:30 daily in the configured `TZ`. The timers
use host local time for integrity on Sunday at 03:20 (+0–20 min) and session
maintenance daily at 04:10 (+0–15 min). Review backup failures in the admin panel,
especially after large initial uploads.

## 8. Day 2 and parent handoff

To replace a readable photo drive, attach the replacement under a new name and
activate it first. In **Admin → Drives**, choose **Remove drive** for the old
disk and let it drain. Verify `sudo make drives-status` shows it as emptied and
released. Then run `sudo make add-drive DRIVE_ARGS='--remove ssd1'`, confirm the
name and unplug after it unmounts. For a failed photo disk, leave its assignment
in place and recover the originals from a verified backup before changing
storage assignments. Contact the operator if the panel cannot drain it.

For a backup disk, switch its backup target in the panel and verify a restore
from the replacement. Then remove the old disk's host assignment with the same
command, using its backup name.

Monthly: check `df -h / /srv/family-photo`, `sudo smartctl --scan-open`, then
`sudo smartctl -a "$MEDIA_DISK"` (re-enter the by-id path after a new shell).
Use `sudo smartctl -t short "$MEDIA_DISK"`, wait the reported duration and read
`sudo smartctl -l selftest "$MEDIA_DISK"`; a USB bridge may need `-d sat`.
Monitor reallocated/pending sectors, temperature and test failures. Investigate
read errors immediately. A SMART PASS does not replace backups.

For OS/Docker updates, first ensure a checked backup exists, then
`sudo apt-get update` and `sudo apt-get upgrade`; reboot in a planned window
and confirm automatic unlock. Keep the owner available with the recovery
passphrase if unlock fails. Check preflight, timers, `/app/` and a video
afterward. For a repo update: `git status --short`, record `git rev-parse HEAD`,
read release/migration notes, `git pull --ff-only`, review image version changes
in `.env`, then `make config` and `make tailnet-up` (rebuilds and migrates).
Do not run arbitrary `down -v` or disk/cache cleanup commands. A DB migration
may require backup recovery for rollback; an old binary alone is insufficient.

At the 200 GiB floor the gateway rejects new uploads/readiness; preserve
existing originals and add capacity rather than deleting files under `originals`.
A completely full SSD can also stop PostgreSQL/backups. Monitor both disks.
After power loss, PostgreSQL uses crash recovery and pending uploads reconcile;
confirm automatic unlock/mount, then inspect logs and run `sudo make integrity-cycle`.
Do not assume a successful reboot proves all stored bytes are sound.

Give parents the tested HTTPS bookmark and this short checklist: turn on
Tailscale, check Wi-Fi/cellular, retry the bookmark, check the server has power
and its disk is connected, then contact the operator. Do not unplug a running
disk, reset the server, change its name, or delete phone originals to fix access.
The operator checks `sudo make host-preflight`, `make status`,
`docker compose --profile tailnet logs --tail=100 tailscale upload-gateway postgres`,
disk space and `journalctl -u docker -b`. Keep phone originals until an off-site
backup **and** restore drill pass. Follow [go-live](go-live.md) for the remaining
alerts/account controls before handing over.
