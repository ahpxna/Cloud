#!/usr/bin/env bash
# Linux media readiness check. The main media mount must resolve through an
# active dm-crypt/LUKS mapping. A manual check creates transient hard-link probes.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/lib/load-env.sh
source "$repo_root/scripts/lib/load-env.sh"
# shellcheck source=scripts/lib/host-drives.sh
source "$repo_root/scripts/lib/host-drives.sh"
cd "$repo_root"

failures=0
warnings=0

pass() { printf 'PASS  %s\n' "$*"; }
warn() { printf 'WARN  %s\n' "$*"; warnings=$((warnings + 1)); }
fail() { printf 'FAIL  %s\n' "$*"; failures=$((failures + 1)); }

require_command() {
  if command -v "$1" >/dev/null 2>&1; then
    pass "command available: $1"
  else
    fail "missing command: $1"
  fi
}

if [[ "$(uname -s)" != "Linux" ]]; then
  fail "this preflight must run on the future Linux host, not $(uname -s)"
  exit 2
fi
if (( EUID != 0 )); then
  fail 'Run sudo make host-preflight to check devices and service ownership.'
  exit 2
fi
startup=0
case "${1:-}" in
  '') ;;
  --startup) startup=1 ;;
  *) echo 'Usage: sudo make host-preflight [PREFLIGHT_ARGS=--startup]' >&2; exit 2 ;;
esac
load_dotenv "$repo_root/.env" PHOTO_MEDIA_MOUNT PHOTO_MEDIA_DEVICE_UUID \
  PHOTO_MEDIA_MIN_FREE_GIB PHOTO_MEDIA_HOST_ROOT

media_mount="${PHOTO_MEDIA_MOUNT:-}"
media_uuid="${PHOTO_MEDIA_DEVICE_UUID:-}"
minimum_free_gib="${PHOTO_MEDIA_MIN_FREE_GIB:-200}"

if [[ -z "$media_mount" ]]; then
  fail "set PHOTO_MEDIA_MOUNT to the mounted media volume, e.g. /srv/family-photo"
fi
if [[ -z "$media_uuid" ]]; then
  fail "set PHOTO_MEDIA_DEVICE_UUID to the expected filesystem UUID"
fi
if ! [[ "$minimum_free_gib" =~ ^[0-9]+$ ]]; then
  fail "PHOTO_MEDIA_MIN_FREE_GIB must be a whole number"
fi

for tool in findmnt findfs mountpoint realpath df stat lsblk cryptsetup docker blkid setpriv; do
  require_command "$tool"
done
if (( failures )); then exit 1; fi

if [[ -n "$media_mount" && -d "$media_mount" ]]; then
  if ! mountpoint -q "$media_mount"; then
    fail "$media_mount is not a mountpoint (refusing an underlying root directory)"
  fi
  source_device="$(findmnt --noheadings --output SOURCE --target "$media_mount" 2>/dev/null | xargs || true)"
  filesystem="$(findmnt --noheadings --output FSTYPE --target "$media_mount" 2>/dev/null | xargs || true)"
  if [[ -z "$source_device" ]]; then
    fail "$media_mount is not a mounted filesystem"
  else
    pass "$media_mount is mounted from $source_device"
  fi

  case "$filesystem" in
    ext4|xfs) pass "media filesystem is $filesystem" ;;
    *) fail "media filesystem must be ext4 or xfs; found ${filesystem:-unknown}" ;;
  esac

  if [[ "$media_mount" == "/" ]]; then
    fail "media volume must be separate from the operating-system root volume"
  fi

  if [[ -n "$media_uuid" ]]; then
    expected_source="$(findfs UUID="$media_uuid" 2>/dev/null || true)"
    if [[ -z "$expected_source" ]]; then
      fail "no local filesystem has UUID $media_uuid"
    elif [[ "$(readlink -f "$expected_source")" != "$(readlink -f "$source_device")" ]]; then
      fail "mounted source $source_device does not match UUID $media_uuid ($expected_source)"
    else
      pass "mounted filesystem UUID matches the expected UUID"
    fi
  fi

  media_root="${PHOTO_MEDIA_HOST_ROOT:-$repo_root/.data/media}"
  if [[ "$(realpath -m "$media_root")" != "$(realpath "$media_mount")/"* ]]; then
    fail "PHOTO_MEDIA_HOST_ROOT must be inside PHOTO_MEDIA_MOUNT"
  else
    pass "media root is inside the checked media mount"
  fi

  if [[ "$minimum_free_gib" =~ ^[0-9]+$ ]]; then
    available_bytes="$(df -PB1 "$media_mount" | awk 'NR == 2 { print $4 }')"
    required_bytes=$((minimum_free_gib * 1024 * 1024 * 1024))
    if [[ -n "$available_bytes" && "$available_bytes" -ge "$required_bytes" ]]; then
      pass "free space is at least ${minimum_free_gib} GiB"
    else
      fail "free space is below ${minimum_free_gib} GiB"
    fi
  fi

  if findmnt --noheadings --output OPTIONS --target "$media_mount" | tr ',' '\n' | grep -qx 'ro'; then
    fail "media filesystem is read-only"
  else
    pass "media filesystem is writable"
  fi

  encryption_verified=0
  if [[ -n "$source_device" && "$source_device" == /dev/* ]] && command -v lsblk >/dev/null 2>&1 && command -v cryptsetup >/dev/null 2>&1; then
    while read -r ancestor ancestor_type ancestor_fstype; do
      [[ -n "$ancestor" ]] || continue
      if [[ "$ancestor_type" != "crypt" ]]; then
        continue
      fi
      crypt_name="$(basename "$ancestor")"
      status_output="$(cryptsetup status "$crypt_name" 2>&1 || true)"
      if ! grep -Eqi '^[[:space:]]*type:[[:space:]]*LUKS[12]?' <<<"$status_output"; then
        fail "dm-crypt ancestor $ancestor is not reported as an active LUKS mapping; run preflight with sufficient privilege"
        continue
      fi
      backing_device="$(lsblk -npo PKNAME "$ancestor" 2>/dev/null | head -n1 | xargs || true)"
      backing_fstype=""
      if [[ -n "$backing_device" ]]; then
        backing_fstype="$(lsblk -ndo FSTYPE "$backing_device" 2>/dev/null | head -n1 | xargs || true)"
      fi
      if [[ "$backing_fstype" != "crypto_LUKS" ]]; then
        fail "active crypt mapping $ancestor does not trace to a crypto_LUKS backing device (${backing_device:-unknown}, fstype=${backing_fstype:-unknown})"
        continue
      fi
      pass "media mount traces through active LUKS mapping $ancestor backed by $backing_device"
      encryption_verified=1
      break
    done < <(lsblk -s -n -p -o NAME,TYPE,FSTYPE "$source_device" 2>/dev/null || true)
  fi
  if [[ "$encryption_verified" -ne 1 ]]; then
    fail "could not prove that $media_mount is backed by an active LUKS dm-crypt mapping"
  fi
else
  [[ -n "$media_mount" ]] && fail "media mount path does not exist: $media_mount"
fi

if [[ -r /etc/crypttab ]] && grep -Eq '^[[:space:]]*[^#[:space:]]+' /etc/crypttab; then
  pass "/etc/crypttab declares at least one encrypted-volume mapping (informational; mount tracing above is authoritative)"
else
  warn "/etc/crypttab has no active mapping declaration; ensure encrypted media unlock is intentionally managed"
fi

if command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
  pass "Docker Compose is available"
else
  fail "Docker Compose plugin is not available"
fi

probe_drive_write() {
  setpriv --reuid "$photo_uid" --regid "$photo_gid" --clear-groups --no-new-privs \
    bash -eu -c '
      umask 077
      probe=$(mktemp -d -- "$1/.preflight.XXXXXX")
      trap '\''if [[ -e "$probe/link" ]]; then unlink -- "$probe/link"; fi
              if [[ -e "$probe/file" ]]; then unlink -- "$probe/file"; fi
              rmdir -- "$probe"'\'' EXIT
      printf "preflight\n" > "$probe/file"
      ln -- "$probe/file" "$probe/link"
      [[ "$probe/file" -ef "$probe/link" ]]
    ' bash "$1"
}

check_drive_parent() {
  local parent=$1 spec target fs options option missing
  if ! drive_parent_safe "$parent" || ! drive_parent_shared "$parent"; then
    fail "$parent must be a root-controlled shared mount. Run sudo make add-drive DRIVE_ARGS=--prepare."
    return
  fi
  pass "$parent is a shared mount"
  while read -r spec target fs options _; do
    if ! drive_name_valid "${target##*/}" || [[ "$spec" != UUID=* ]] ||
       ! drive_uuid_valid "${spec#UUID=}" || [[ "$fs" != ext4 && "$fs" != xfs ]]; then
      fail "$target must be a named ext4 or XFS drive configured by UUID."
      continue
    fi
    if [[ "$(drive_fstab_rows "$target")" == *$'\n'* ]]; then
      fail "Duplicate fstab entries for $target"
      continue
    fi
    missing=0
    for option in nofail x-systemd.device-timeout=10s noatime nosuid nodev noexec; do
      if [[ ",$options," != *",$option,"* ]]; then
        fail "$target fstab entry is missing $option"
        missing=1
      fi
    done
    if (( missing )); then continue; fi
    if ! mountpoint -q -- "$target"; then
      if (( startup )) && drive_underlay_safe "$target"; then
        warn "$target is absent; its underlying directory is protected"
      else
        fail "$target is not mounted"
      fi
    elif ! drive_mount_matches "$target" "${spec#UUID=}" "$fs"; then
      fail "$target is mounted with the wrong UUID, filesystem or mount options"
    elif [[ "$(stat -c '%u:%g:%a' -- "$target")" != "$photo_uid:$photo_gid:700" ]]; then
      fail "$target must be owned by $photo_uid:$photo_gid with mode 0700"
    elif (( startup )); then
      pass "$target UUID, ownership and mount options checked"
    elif probe_drive_write "$target"; then
      pass "$target is writable by $photo_uid:$photo_gid and supports hard links"
    else
      fail "Write or hard-link probe failed for $target"
    fi
  done < <(drive_fstab_children "$parent")
}

if load_host_drives; then
  check_drive_parent "$photo_parent"
  check_drive_parent "$backup_parent"
else
  fail 'Optional drive configuration is invalid'
fi

if [[ "$failures" -gt 0 ]]; then
  printf 'Host preflight failed: %d failure(s), %d warning(s). Do not store family originals.\n' "$failures" "$warnings" >&2
  exit 1
fi

printf 'Host preflight passed with %d warning(s).\n' "$warnings"
