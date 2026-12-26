#!/usr/bin/env bash
# Linux storage readiness check. Persistent storage must resolve through active
# dm-crypt/LUKS mappings. A manual check creates transient hard-link probes.
set -euo pipefail
export LC_ALL=C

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

for tool in findmnt findfs mountpoint realpath df stat lsblk cryptsetup docker blkid setpriv swapon; do
  require_command "$tool"
done
if (( failures )); then exit 1; fi

check_luks_path() {
  local path=$1 label=$2 source
  if source=$(drive_path_source "$path") && drive_device_on_luks "$source"; then
    pass "$label traces through active LUKS storage ($source)"
  else
    fail "could not prove that $label ($path) is backed by active LUKS dm-crypt storage"
  fi
}

check_swap() {
  local swaps source device kname
  if ! swaps=$(swapon --show=NAME --noheadings --raw); then
    fail 'Could not read active swap.'
    return
  fi
  if [[ -z "$swaps" ]]; then
    pass 'swap is disabled'
    return
  fi
  while IFS= read -r source; do
    [[ -n "$source" ]] || continue
    printf -v source '%b' "$source"
    if [[ -b "$source" ]]; then
      if ! device=$(realpath -- "$source") ||
         ! kname=$(lsblk -dnro KNAME -- "$device"); then
        fail "could not identify swap device $source"
        continue
      fi
      if [[ "$kname" =~ ^zram[0-9]+$ && -d "/sys/class/block/$kname" ]]; then
        pass "swap $source uses zram"
      elif drive_device_on_luks "$device"; then
        pass "swap $source is backed by active LUKS storage"
      else
        fail "swap $source must be on LUKS, use zram, or be disabled"
      fi
    elif [[ -f "$source" ]] && drive_path_on_luks "$source"; then
      pass "swap file $source is stored on active LUKS storage"
    else
      fail "swap $source must be on LUKS, use zram, or be disabled"
    fi
  done <<< "$swaps"
}

check_luks_path / 'operating-system root filesystem'
check_luks_path "$repo_root/.data/postgres" 'PostgreSQL data filesystem'
check_swap

if [[ -n "$media_mount" && -d "$media_mount" ]]; then
  if ! mountpoint -q "$media_mount"; then
    fail "$media_mount is not a mountpoint (refusing an underlying root directory)"
  fi
  if ! source_device=$(findmnt -rn --first-only --nofsroot -o SOURCE --target "$media_mount"); then
    source_device=
  fi
  printf -v source_device '%b' "$source_device"
  if ! filesystem=$(findmnt -rn --first-only -o FSTYPE --target "$media_mount"); then
    filesystem=
  fi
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
    if ! expected_source=$(findfs UUID="$media_uuid" 2>/dev/null); then
      expected_source=
    fi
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

  if ! media_options=$(findmnt -rn --first-only -o OPTIONS --target "$media_mount"); then
    fail "could not read media mount options"
  elif [[ ",$media_options," == *,ro,* ]]; then
    fail "media filesystem is read-only"
  else
    pass "media filesystem is writable"
  fi

  check_luks_path "$media_mount" 'media mount'
else
  [[ -n "$media_mount" ]] && fail "media mount path does not exist: $media_mount"
fi

if ! drive_crypttab_safe; then
  fail '/etc/crypttab must be absent or a root-controlled regular file'
elif [[ -r /etc/crypttab ]] && grep -Eq '^[[:space:]]*[^#[:space:]]+' /etc/crypttab; then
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
  local parent=$1 spec target fs options option missing mapper luks_uuid keyfile
  local rows mount_targets mounted_target
  if ! drive_parent_safe "$parent" || ! drive_parent_shared "$parent"; then
    fail "$parent must be a root-controlled shared mount. Run sudo make add-drive DRIVE_ARGS=--prepare."
    return
  fi
  pass "$parent is a shared mount"
  if ! rows=$(drive_fstab_children "$parent"); then
    fail "Could not read fstab assignments for $parent"
    return
  fi
  while read -r spec target fs options _; do
    [[ -n "$target" ]] || continue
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
    if ! mapper=$(drive_mapper_for_target "$target") ||
       ! luks_uuid=$(drive_crypttab_uuid "$mapper"); then
      fail "$target must have a valid managed LUKS mapping in /etc/crypttab"
      continue
    fi
    keyfile="$drive_key_dir/$mapper.key"
    if ! drive_keyfile_safe "$keyfile"; then
      fail "$target must have a root-owned 64-byte keyfile with mode 0600 in $drive_key_dir"
      continue
    fi
    if ! mountpoint -q -- "$target"; then
      if [[ -e "/dev/mapper/$mapper" || -L "/dev/mapper/$mapper" ]]; then
        if ! drive_mapping_matches "$mapper" "$luks_uuid"; then
          fail "$mapper does not match its LUKS2 crypttab assignment"
          continue
        fi
        if [[ "$(blkid -p -s UUID -o value -- "/dev/mapper/$mapper")" != "${spec#UUID=}" ||
              "$(blkid -p -s TYPE -o value -- "/dev/mapper/$mapper")" != "$fs" ]]; then
          fail "$mapper has an unexpected inner filesystem or UUID"
          continue
        fi
      fi
      if (( startup )) && drive_underlay_safe "$target"; then
        warn "$target is absent; its underlying directory is protected"
      else
        fail "$target is not mounted"
      fi
    elif ! drive_mount_matches "$target" "${spec#UUID=}" "$fs"; then
      fail "$target is not mounted through the expected LUKS2 mapping, UUID, filesystem and mount options"
    elif [[ "$(stat -c '%u:%g:%a' -- "$target")" != "$photo_uid:$photo_gid:700" ]]; then
      fail "$target must be owned by $photo_uid:$photo_gid with mode 0700"
    elif (( startup )); then
      pass "$target LUKS2 mapping, UUID, ownership and mount options checked"
    elif probe_drive_write "$target"; then
      pass "$target LUKS2 mapping checked; writable by $photo_uid:$photo_gid and supports hard links"
    else
      fail "Write or hard-link probe failed for $target"
    fi
  done <<< "$rows"

  if ! mount_targets=$(findmnt -rn -o TARGET); then
    fail "Could not inspect mounts under $parent"
    return
  fi
  while IFS= read -r mounted_target; do
    [[ "$mounted_target" == "$parent/"* ]] || continue
    [[ "${mounted_target#"$parent/"}" != */* ]] || continue
    if [[ -z "$(drive_fstab_rows "$mounted_target")" ]]; then
      fail "$mounted_target is an unmanaged drive mount"
    fi
  done <<< "$mount_targets"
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
