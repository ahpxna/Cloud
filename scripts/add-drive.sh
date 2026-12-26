#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C

usage() {
  echo 'Usage: sudo make add-drive [DRIVE_ARGS="--dry-run | --prepare | --remove NAME"]'
  echo '       sudo make drives-status'
}
die() { printf 'Error: %s\n' "$*" >&2; exit 1; }

dry_run=0
action=add
name=
while (( $# )); do
  case "$1" in
    --dry-run) dry_run=1 ;;
    --prepare) [[ "$action" == add ]] || die 'Choose one operation.'; action=prepare ;;
    --status) [[ "$action" == add ]] || die 'Choose one operation.'; action=status ;;
    --remove)
      [[ "$action" == add && $# -ge 2 ]] || die 'Use --remove NAME.'
      action=remove
      name=$2
      shift
      ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
  esac
  shift
done

[[ "$(uname -s)" == Linux && "$EUID" == 0 ]] || die 'Run this command with sudo on the Linux host.'
repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/lib/load-env.sh
source "$repo_root/scripts/lib/load-env.sh"
# shellcheck source=scripts/lib/host-drives.sh
source "$repo_root/scripts/lib/host-drives.sh"
cd "$repo_root"
load_host_drives
for tool in lsblk blkid wipefs findmnt mountpoint swapon flock mount umount stat; do
  command -v "$tool" >/dev/null || die "Install $tool."
done
[[ -f /etc/fstab && ! -L /etc/fstab ]] || die 'Expected /etc/fstab to be a regular file.'
for parent in "$photo_parent" "$backup_parent"; do
  drive_parent_safe "$parent" || die "$parent must have root-owned, non-writable path components."
done
if (( ! dry_run )) && [[ "$action" != status ]]; then
  exec 9<>/run/family-photo-drives.lock
  flock -n 9 || die 'Another drive operation is running.'
fi

fstab_options=nofail,x-systemd.device-timeout=10s,noatime,nosuid,nodev,noexec,x-family-photo.drive
marker=.family-photo-volume.json
released_marker=.family-photo-volume-released.json

run() {
  if (( dry_run )); then
    printf 'Would run:'
    printf ' %q' "$@"
    printf '\n'
  else
    "$@"
  fi
}

fstab_change() {
  local target=$1 expected=$2 entry=$3 before next
  if (( dry_run )); then
    if [[ -n "$entry" ]]; then
      printf 'Would add to /etc/fstab: %s\n' "$entry"
    else
      printf 'Would remove the /etc/fstab entry for %s\n' "$target"
    fi
    return
  fi
  before=$(sha256sum /etc/fstab)
  [[ "$(drive_fstab_rows "$target")" == "$expected" ]] || die "fstab assignment changed for $target."
  next=$(mktemp /etc/.family-photo-fstab.XXXXXX)
  awk -v target="$target" '$1 ~ /^#/ || $2 != target' /etc/fstab > "$next"
  if [[ -n "$entry" ]]; then printf '%s\n' "$entry" >> "$next"; fi
  chown --reference=/etc/fstab -- "$next"
  chmod --reference=/etc/fstab -- "$next"
  [[ "$before" == "$(sha256sum /etc/fstab)" ]] || die "fstab changed concurrently. Review $next."
  mv -fT -- "$next" /etc/fstab
}

reload_units() {
  if [[ -d /run/systemd/system ]]; then run systemctl daemon-reload; fi
}

prepare_parent() {
  local parent=$1 row source fs options mount_targets
  row=$(drive_fstab_rows "$parent")
  if [[ -n "$row" ]]; then
    read -r source _ fs options _ <<< "$row"
    [[ "$row" != *$'\n'* && "$source" == "$parent" && "$fs" == none &&
       "$options" == bind,shared ]] || die "Conflicting fstab entry for $parent."
  fi
  if ! mountpoint -q -- "$parent"; then
    mount_targets=$(findmnt -rn -o TARGET) || die 'Could not read the mount table.'
    if awk -v root="$parent/" 'index($0,root)==1 {found=1} END {exit !found}' <<< "$mount_targets"; then
      die "Unmount the existing child mount(s) under $parent before preparing the parent."
    fi
    run install -d -o root -g root -m 0755 -- "$parent"
    run mount -o bind,shared -- "$parent" "$parent"
  elif ! drive_parent_shared "$parent"; then
    run mount --make-shared -- "$parent"
  fi
  if (( ! dry_run )); then
    drive_parent_shared "$parent" || die "Could not make $parent shared."
  fi
  if [[ -z "$row" ]]; then
    fstab_change "$parent" '' "$parent $parent none bind,shared 0 0"
  fi
}

prepare_parents() {
  prepare_parent "$photo_parent"
  prepare_parent "$backup_parent"
}

protected_mounts() {
  local path docker_root=/var/lib/docker
  if [[ -S /var/run/docker.sock ]]; then
    docker_root=$(docker -H unix:///var/run/docker.sock info --format '{{.DockerRootDir}}') || return 1
    [[ "$docker_root" == /* ]] || return 1
  fi
  for path in / /boot /boot/efi "$media_root" "$docker_root"; do
    if [[ -e "$path" ]]; then findmnt -rn --first-only -o TARGET --target "$path" || return 1; fi
  done
}

scan_usage() {
  local swaps source
  live_mounts=$(findmnt -rn -o MAJ:MIN,TARGET,SOURCE) || die 'Could not read the mount table.'
  reserved_mounts=$(protected_mounts) || die 'Could not identify protected system, Docker or media mounts.'
  reserved_devices=$(findmnt --fstab --evaluate -rn -o SOURCE,TARGET) || {
    if awk '$1 !~ /^#/ && NF >= 2 { found=1 } END { exit !found }' /etc/fstab; then
      die 'Could not read the fstab device assignments.'
    fi
  }
  swaps=$(swapon --show=NAME --noheadings --raw) || die 'Could not read active swap.'
  swap_devices=
  while IFS= read -r source; do
    [[ -n "$source" ]] || continue
    printf -v source '%b' "$source"
    if [[ -b "$source" ]]; then
      source=$(realpath -- "$source") || die 'Could not identify the active swap device.'
    else
      source=$(findmnt -rn --first-only --nofsroot -o SOURCE --target "$source") ||
        die 'Could not identify the mount holding active swap.'
    fi
    swap_devices+="$source"$'\n'
  done <<< "$swaps"
}

disk_for() {
  local device=$1 parent type
  type=$(lsblk -dnro TYPE -- "$device") || return 1
  case "$type" in
    disk) printf '%s\n' "$device" ;;
    part)
      parent=$(lsblk -dnrpo PKNAME -- "$device") || return 1
      [[ -b "$parent" ]] && printf '%s\n' "$parent"
      ;;
    *) return 1 ;;
  esac
}

disk_available() {
  local device=$1 allowed=${2:-} disk tree kname type number ro fs maj path source holders
  disk=$(disk_for "$device") || return 1
  tree=$(lsblk -nr -o KNAME,TYPE,MAJ:MIN,RO,FSTYPE -- "$disk") || return 1
  while read -r kname type number ro fs; do
    [[ "$ro" == 0 ]] || return 1
    case "$type" in disk|part|loop) ;; *) return 1 ;; esac
    holders=$(find "/sys/class/block/$kname/holders/" -mindepth 1 -maxdepth 1 -print -quit) || return 1
    [[ -z "$holders" ]] || return 1
    case "$fs" in btrfs|zfs_member|*_raid_member|LVM2_member|crypto_LUKS|swap) return 1 ;; esac
    if [[ "$type" == part && "$device" == "$disk" ]]; then return 1; fi
    while read -r maj path source; do
      [[ "$number" == "$maj" || "/dev/$kname" == "${source%%\[*}" ]] || continue
      [[ -n "$allowed" && "$allowed" == "$path" && "$device" == "/dev/$kname" ]] || return 1
      if grep -Fxq -- "$path" <<< "$reserved_mounts"; then return 1; fi
    done <<< "$live_mounts"
    while read -r source path; do
      [[ -n "$source" ]] || continue
      printf -v source '%b' "$source"
      [[ -b "$source" && "$(realpath -- "$source")" == "/dev/$kname" ]] || continue
      [[ -n "$allowed" && "$allowed" == "$path" && "$device" == "/dev/$kname" ]] || return 1
    done <<< "$reserved_devices"
    if awk -v dev="/dev/$kname" '$0==dev {found=1} END {exit !found}' <<< "$swap_devices"; then return 1; fi
  done <<< "$tree"
}

disk_stamp() {
  local device=$1 disk sequence
  disk=$(disk_for "$device") || return 1
  sequence=$(cat "/sys/class/block/${disk##*/}/diskseq") || return 1
  printf '%s %s\n' "$sequence" "$(stat -c '%t:%T' -- "$device")"
}

# The boot sector of exFAT and NTFS also looks like a partition table.
disk_content() {
  local types
  types=$(wipefs --noheadings --output TYPE -- "$1") || return 1
  sort -u <<< "$types" | awk '
    { type[NR]=$1; if ($1 == "exfat" || $1 == "ntfs") foreign=1 }
    END { for (i=1; i<=NR; i++) if (type[i] != "" && !(foreign && type[i] == "dos")) print type[i] }'
}

show_candidates() {
  local inventory device disk type content model transport size label fs
  inventory=$(lsblk -lnpo NAME,TYPE) || die 'Could not list block devices.'
  printf '%-21s %-9s %-10s %-23s %-10s %-18s %s\n' Device Size Connection Model Filesystem Label 'Content (signatures)'
  while read -r device type; do
    case "$type" in disk|part) ;; *) continue ;; esac
    [[ -b "$device" && "$(lsblk -bdnro SIZE -- "$device")" != 0 ]] && disk_available "$device" || continue
    disk=$(disk_for "$device")
    model=$(lsblk -dno MODEL -- "$disk")
    transport=$(lsblk -dnro TRAN -- "$disk")
    size=$(lsblk -dnro SIZE -- "$device")
    fs=$(lsblk -dnro FSTYPE -- "$device")
    label=$(lsblk -dno LABEL -- "$device")
    content=$(disk_content "$device") || continue
    printf '%-21s %-9s %-10s %-23s %-10s %-18s %s\n' "$device" "$size" "${transport:-unknown}" \
      "${model:-unknown}" "${fs:--}" "${label:--}" "${content//$'\n'/,}"
  done <<< "$inventory"
}

prompt() {
  local var=$1 message=$2
  printf '%s' "$message" >&2
  IFS= read -r "$var" || die 'Input cancelled.'
}

protect_underlay() {
  local target=$1 contents
  [[ ! -L "$target" ]] || die "$target is a symlink."
  if [[ -e "$target" ]]; then
    contents=$(find "$target" -mindepth 1 -maxdepth 1 -print -quit) || die "Could not inspect $target."
    [[ -d "$target" && -z "$contents" ]] ||
      die "$target contains existing data. Move it out before mounting a drive."
  fi
  run install -d -o root -g root -m 000 -- "$target"
  if (( ! dry_run )); then
    drive_underlay_safe "$target" || die "Could not protect the empty directory $target."
  fi
}

smart_monitor() {
  local disk=$1 transport
  command -v smartctl >/dev/null || return 0
  transport=$(lsblk -dnro TRAN -- "$disk")
  if [[ "$transport" == nvme ]]; then
    run smartctl -H -- "$disk" || echo 'Check NVMe health with smartctl.' >&2
  elif ! run smartctl -s on -- "$disk"; then
    if [[ "$transport" != usb ]] || ! run smartctl -d sat -s on -- "$disk"; then
      echo 'SMART is unavailable through this device or enclosure.' >&2
    fi
  fi
  if [[ -d /run/systemd/system ]]; then
    run systemctl enable --now smartmontools.service || echo 'Check the smartmontools service configuration.' >&2
  fi
}

add_drive() {
  local selected role target other row spec uuid fs content stamp serial confirm answer matches source
  local device disk allowed= existing=0 mounted=0
  scan_usage
  show_candidates
  prompt selected 'Device path (an existing assignment can be selected again): '
  [[ "$selected" =~ ^/dev/[a-zA-Z0-9/_.+-]+$ && -b "$selected" ]] || die 'Select a block device under /dev.'
  device=$(realpath -- "$selected")
  [[ "$device" =~ ^/dev/[a-zA-Z0-9_.+-]+$ ]] || die 'Select a whole disk or partition.'
  disk=$(disk_for "$device") || die 'Select a whole disk or partition.'
  stamp=$(disk_stamp "$device") || die 'Could not verify the disk identity.'
  prompt role 'Use for photos or backup? '
  prompt name 'Drive name: '
  drive_name_valid "$name" || die 'Use 1–31 lowercase letters, digits or hyphens, starting with a letter or digit.'
  case "$role" in
    photos) target="$photo_parent/$name"; other="$backup_parent/$name" ;;
    backup) target="$backup_parent/$name"; other="$photo_parent/$name" ;;
    *) die 'Choose photos or backup.' ;;
  esac
  [[ -z "$(drive_fstab_rows "$other")" ]] || die "The name $name is already assigned to the other role."
  row=$(drive_fstab_rows "$target")
  if [[ -n "$row" ]]; then
    read -r spec _ fs _ <<< "$row"
    uuid=${spec#UUID=}
    [[ "$row" != *$'\n'* && "$spec" == UUID=* && "$row" == *"$fstab_options "* ]] &&
      drive_uuid_valid "$uuid" &&
      [[ "$uuid" == "$(blkid -p -s UUID -o value -- "$device")" ]] ||
      die "The existing fstab assignment for $target belongs to a different or unmanaged drive."
    allowed=$target
    existing=1
  fi
  scan_usage
  disk_available "$device" "$allowed" || die 'Disk is in use or reserved by the system, media, swap or another mount.'
  if mountpoint -q -- "$target"; then
    (( existing )) && drive_mount_matches "$target" "$uuid" "$fs" ||
      die "$target has an unexpected mount."
    mounted=1
  fi
  content=$(disk_content "$device") || die 'Could not read device signatures.'
  case "$content" in
    ext4|xfs) fs=$content ;;
    ''|exfat|ntfs)
      fs=ext4
      if [[ -n "$content" ]]; then
        echo "$content is refused for both roles because it cannot provide the required Unix ownership, modes and hard links."
        prompt answer 'Erase it and format as ext4? Type yes to proceed: '
        [[ "$answer" == yes ]] || die 'Filesystem kept. Choose an ext4 or XFS drive.'
      fi
      serial=$(lsblk -dno SERIAL -- "$disk" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//')
      printf 'Formatting %s will erase its contents.\n' "$device"
      prompt confirm "Type the exact disk serial (${serial:-unavailable}) or device name (${device##*/}): "
      [[ "$confirm" == "${device##*/}" || ( -n "$serial" && "$confirm" == "$serial" ) ]] ||
        die 'Confirmation did not match. No format was performed.'
      command -v mkfs.ext4 >/dev/null || die 'Install e2fsprogs to format ext4.'
      ;;
    *) die "Unsupported or mixed signatures on $device: $content. Use an ext4/XFS filesystem or a blank device." ;;
  esac

  prepare_parents
  if (( ! mounted )); then
    protect_underlay "$target"
    scan_usage
    disk_available "$device" "$allowed" && [[ "$stamp" == "$(disk_stamp "$device")" &&
      "$content" == "$(disk_content "$device")" ]] || die 'The selected disk changed. Start again.'
    case "$content" in
      exfat|ntfs) run wipefs --all -- "$device" ;;
    esac
    case "$content" in
      ''|exfat|ntfs) run mkfs.ext4 -F -m 0 -L "${name:0:16}" -- "$device" ;;
    esac
    uuid=$(blkid -p -s UUID -o value -- "$device" || true)
    if (( dry_run )) && [[ -z "$content" || "$content" == exfat || "$content" == ntfs ]]; then
      uuid='<new-filesystem-uuid>'
    else
      drive_uuid_valid "$uuid" || die "Could not identify the $fs filesystem UUID."
      matches=$(blkid -c /dev/null -o device -t "UUID=$uuid") || die "Cannot resolve UUID $uuid."
      [[ "$matches" != *$'\n'* && "$(realpath -- "$matches")" == "$device" ]] ||
        die "UUID $uuid is not unique to $device."
    fi
    if (( ! existing )); then
      fstab_change "$target" '' "UUID=$uuid $target $fs $fstab_options 0 0"
    fi
    run mount -- "$target"
  fi
  if (( ! dry_run )); then
    drive_mount_matches "$target" "$uuid" "$fs" || die "$target did not mount with the expected UUID, filesystem and options."
    source=$(findmnt -rn --first-only -o SOURCE --mountpoint "$target") || die "Could not identify the device mounted at $target."
    [[ "$(realpath -- "$source")" == "$device" && "$stamp" == "$(disk_stamp "$device")" ]] ||
      die "The selected disk changed. Review the mount at $target before trying again."
  fi
  run chown -- "$photo_uid:$photo_gid" "$target"
  run chmod -- 0700 "$target"
  reload_units
  smart_monitor "$disk"
  if (( ! dry_run )); then printf 'Ready at %s. Select %s in the admin panel.\n' "$target" "$name"; fi
}

photo_release_status() {
  local target=$1 path entry release mount_targets unused=1
  [[ ! -e "$target/$marker" && ! -L "$target/$marker" ]] || { echo 'in use'; return 1; }
  mount_targets=$(findmnt -rn -o TARGET) || { echo 'cannot inspect mounts'; return 1; }
  if awk -v prefix="$target/" 'index($0,prefix)==1 {found=1} END {exit !found}' <<< "$mount_targets"; then
    echo 'nested mounts remain'
    return 1
  fi
  for path in "$target"/{originals,.incoming,.purging}; do
    if [[ -e "$path" || -L "$path" ]]; then
      unused=0
      [[ -d "$path" && ! -L "$path" ]] || { echo 'unexpected photo storage path'; return 1; }
      entry=$(find "$path" -xdev ! -type d -print -quit) || return 1
      [[ -z "$entry" ]] || { echo 'files remain'; return 1; }
    fi
  done
  if [[ ! -e "$target/$released_marker" && ! -L "$target/$released_marker" ]]; then
    if (( unused )); then echo 'unused'; return; fi
    echo 'release marker missing'
    return 1
  fi
  command -v python3 >/dev/null || { echo 'python3 is required to read the release marker'; return 1; }
  release=$(python3 -I - "$target/$released_marker" "${target##*/}" <<'PY'
import datetime
import json
import os
import stat
import sys
import uuid

try:
    fd = os.open(sys.argv[1], os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as marker_file:
        if not stat.S_ISREG(os.fstat(marker_file.fileno()).st_mode):
            sys.exit(1)
        raw = marker_file.read(4097)
    if len(raw) > 4096:
        sys.exit(1)
    marker = json.loads(raw)
    volume_id = marker["volume_id"]
    timestamp = marker["released_at"]
    if marker["name"] != sys.argv[2] or str(uuid.UUID(volume_id)) != volume_id:
        sys.exit(1)
    if not timestamp.endswith("Z") or "T" not in timestamp:
        sys.exit(1)
    datetime.datetime.fromisoformat(timestamp[:-1] + "+00:00")
    print(volume_id)
except (OSError, ValueError, KeyError, TypeError, AttributeError):
    sys.exit(1)
PY
  ) || { echo 'invalid release marker'; return 1; }
  printf 'emptied and released (%s)\n' "$release"
}

show_status() {
  local spec target fs state
  while read -r spec target fs _; do
    if [[ "$spec" != UUID=* ]] || ! drive_mount_matches "$target" "${spec#UUID=}" "$fs"; then
      state='missing or unexpected mount'
    else
      state=$(photo_release_status "$target") || :
    fi
    printf '%s  %s\n' "${target##*/}" "$state"
  done < <(drive_fstab_children "$photo_parent")
}

remove_drive() {
  local target photo_row backup_row row spec fs confirm uuid
  drive_name_valid "$name" || die 'Invalid drive name.'
  photo_row=$(drive_fstab_rows "$photo_parent/$name")
  backup_row=$(drive_fstab_rows "$backup_parent/$name")
  [[ -z "$photo_row" || -z "$backup_row" ]] || die 'The name is used for both roles. Resolve the duplicate first.'
  target="$backup_parent/$name"
  row=$backup_row
  if [[ -n "$photo_row" ]]; then
    target="$photo_parent/$name"
    row=$photo_row
  fi
  if [[ -z "$row" ]]; then
    echo "No fstab assignment for $name."
    return
  fi
  read -r spec _ fs _ <<< "$row"
  uuid=${spec#UUID=}
  [[ "$row" != *$'\n'* && "$spec" == UUID=* && "$row" == *"$fstab_options "* ]] &&
    drive_uuid_valid "$uuid" || die "$target is not managed by add-drive."
  if [[ "$target" == "$photo_parent/"* ]] && ! mountpoint -q -- "$target"; then
    die 'Reconnect and mount the photo drive so its marker can be checked before removal.'
  fi
  if mountpoint -q -- "$target"; then
    drive_mount_matches "$target" "$uuid" "$fs" || die "$target has an unexpected mount."
  else
    drive_underlay_safe "$target" || die "$target is not a protected empty mount point."
  fi
  prompt confirm "Remove $target from this host? Type $name to confirm: "
  [[ "$confirm" == "$name" ]] || die 'Removal cancelled.'
  if mountpoint -q -- "$target"; then
    drive_mount_matches "$target" "$uuid" "$fs" || die "$target changed before removal."
    if [[ "$target" == "$photo_parent/"* ]]; then
      photo_release_status "$target" ||
        die 'Open Admin → Drives → Remove drive and wait until it says the drive can be unplugged.'
    fi
    run umount -- "$target"
  fi
  if (( ! dry_run )); then drive_underlay_safe "$target" || protect_underlay "$target"; fi
  fstab_change "$target" "$row" ''
  reload_units
  if (( ! dry_run )); then printf 'Removed the host assignment for %s.\n' "$target"; fi
}

case "$action" in
  add) add_drive ;;
  prepare) prepare_parents; reload_units ;;
  remove) remove_drive ;;
  status) show_status ;;
esac
