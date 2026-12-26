#!/usr/bin/env bash
set -euo pipefail
set +x
set +a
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
for tool in lsblk blkid wipefs findmnt mountpoint swapon flock mount umount stat cryptsetup od dd; do
  command -v "$tool" >/dev/null || die "Install $tool."
done
[[ -f /etc/fstab && ! -L /etc/fstab ]] || die 'Expected /etc/fstab to be a regular file.'
drive_crypttab_safe || die 'Expected /etc/crypttab to be absent or a root-controlled regular file.'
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

crypttab_change() {
  local mapper=$1 expected=$2 entry=$3 before= next present=0
  if (( dry_run )); then
    if [[ -n "$entry" ]]; then
      printf 'Would add to /etc/crypttab: %s\n' "$entry"
    else
      printf 'Would remove the /etc/crypttab entry for %s\n' "$mapper"
    fi
    return
  fi
  drive_crypttab_safe || die '/etc/crypttab is not safe to edit.'
  if [[ -f /etc/crypttab ]]; then
    present=1
    before=$(sha256sum /etc/crypttab)
  fi
  [[ "$(drive_crypttab_rows "$mapper")" == "$expected" ]] ||
    die "crypttab assignment changed for $mapper."
  next=$(mktemp /etc/.family-photo-crypttab.XXXXXX)
  if (( present )); then
    awk -v mapper="$mapper" '$1 ~ /^#/ || $1 != mapper' /etc/crypttab > "$next"
  fi
  if [[ -n "$entry" ]]; then printf '%s\n' "$entry" >> "$next"; fi
  if (( present )); then
    chown --reference=/etc/crypttab -- "$next"
    chmod --reference=/etc/crypttab -- "$next"
    drive_crypttab_safe && [[ -f /etc/crypttab && "$before" == "$(sha256sum /etc/crypttab)" ]] ||
      die "crypttab changed concurrently. Review $next."
    mv -fT -- "$next" /etc/crypttab
  else
    chown root:root -- "$next"
    chmod 0600 -- "$next"
    ln -T -- "$next" /etc/crypttab ||
      die "crypttab appeared concurrently. Review $next."
    rm -- "$next"
  fi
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
    if [[ ! -b "$source" ]]; then
      source=$(findmnt -rn --first-only --nofsroot -o SOURCE --target "$source") ||
        die 'Could not identify the mount holding active swap.'
      printf -v source '%b' "$source"
    fi
    [[ -b "$source" ]] || die 'Could not identify the active swap device.'
    source=$(realpath -- "$source") || die 'Could not identify the active swap device.'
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
  local device=$1 allowed=${2:-} mapper=${3:-} luks_uuid=${4:-}
  local disk tree kname type number ro fs maj path source holders mapped=
  disk=$(disk_for "$device") || return 1
  if [[ -n "$mapper" && -b "/dev/mapper/$mapper" ]]; then
    drive_mapping_matches "$mapper" "$luks_uuid" "$device" || return 1
    mapped=$(realpath -- "/dev/mapper/$mapper") || return 1
  fi
  tree=$(lsblk -nr -o KNAME,TYPE,MAJ:MIN,RO,FSTYPE -- "$disk") || return 1
  while read -r kname type number ro fs; do
    [[ "$ro" == 0 ]] || return 1
    case "$type" in
      disk|part|loop) ;;
      crypt) [[ -n "$mapped" && "/dev/$kname" == "$mapped" ]] || return 1 ;;
      *) return 1 ;;
    esac
    holders=$(find "/sys/class/block/$kname/holders/" -mindepth 1 -maxdepth 1 -print) || return 1
    if [[ -n "$holders" ]]; then
      [[ -n "$mapped" && "/dev/$kname" == "$device" &&
         "$holders" == "/sys/class/block/$kname/holders/${mapped##*/}" ]] || return 1
    fi
    case "$fs" in
      btrfs|zfs_member|*_raid_member|LVM2_member|swap) return 1 ;;
      crypto_LUKS) [[ "/dev/$kname" == "$device" ]] || return 1 ;;
    esac
    if [[ "$type" == part && "$device" == "$disk" ]]; then return 1; fi
    while read -r maj path source; do
      [[ "$number" == "$maj" || "/dev/$kname" == "${source%%\[*}" ]] || continue
      [[ -n "$allowed" && "$allowed" == "$path" && "/dev/$kname" == "$mapped" ]] || return 1
      if grep -Fxq -- "$path" <<< "$reserved_mounts"; then return 1; fi
    done <<< "$live_mounts"
    while read -r source path; do
      [[ -n "$source" ]] || continue
      printf -v source '%b' "$source"
      [[ -b "$source" && "$(realpath -- "$source")" == "/dev/$kname" ]] || continue
      [[ -n "$allowed" && "$allowed" == "$path" && "/dev/$kname" == "$mapped" ]] || return 1
    done <<< "$reserved_devices"
    if awk -v dev="/dev/$kname" '$0==dev {found=1} END {exit !found}' <<< "$swap_devices"; then return 1; fi
  done <<< "$tree"
}

crypttab_available() {
  local device=$1 mapper=$2 uuid=$3 rows assigned spec
  drive_crypttab_safe || return 1
  [[ -f /etc/crypttab ]] || return 0
  rows=$(awk '$1 !~ /^#/ && NF >= 2 {print $1, $2}' /etc/crypttab) || return 1
  while read -r assigned spec; do
    [[ -n "$assigned" && "$assigned" != "$mapper" ]] || continue
    if [[ "$spec" == UUID=* ]]; then
      [[ -z "$uuid" || "${spec#UUID=}" != "$uuid" ]] || return 1
    else
      printf -v spec '%b' "$spec"
      if [[ -b "$spec" && "$(realpath -- "$spec")" == "$device" ]]; then return 1; fi
    fi
  done <<< "$rows"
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

read_recovery() {
  local generate=$1 alphabet=ABCDEFGHJKLMNPQRSTUVWXYZ23456789 random byte i
  local repeated=
  local -a bytes
  export -n repeated
  if ! { exec 8<>/dev/tty; } 2>/dev/null; then
    die 'A controlling terminal is required for the recovery passphrase.'
  fi
  [[ -t 8 ]] || die 'A controlling terminal is required for the recovery passphrase.'
  if (( generate )); then
    random=$(od -An -v -tu1 -N40 /dev/urandom) || die 'Could not generate a recovery passphrase.'
    read -r -a bytes <<< "${random//$'\n'/ }"
    [[ "${#bytes[@]}" == 40 ]] || die 'Could not generate a recovery passphrase.'
    recovery=
    for (( i=0; i<40; i++ )); do
      byte=${bytes[i]}
      if (( i > 0 && i % 5 == 0 )); then recovery+=-; fi
      recovery+="${alphabet:$((byte & 31)):1}"
    done
    printf '\nRecovery passphrase: %s\n' "$recovery" >&8
    printf '%s\n' 'Save this passphrase securely now. It will not be shown again.' \
      'Without it, the drive cannot be read on another computer.' >&8
    printf 'Type the recovery passphrase exactly: ' >&8
    if ! IFS= read -r -s -u 8 repeated; then
      printf '\n' >&8
      die 'Input cancelled. No format was performed.'
    fi
    printf '\n' >&8
    [[ "$repeated" == "$recovery" ]] || die 'Recovery passphrase did not match. No format was performed.'
    unset repeated
  else
    printf 'Enter the recovery passphrase: ' >&8
    if ! IFS= read -r -s -u 8 recovery; then
      printf '\n' >&8
      die 'Input cancelled.'
    fi
    printf '\n' >&8
    [[ -n "$recovery" ]] || die 'The recovery passphrase cannot be empty.'
  fi
  exec 8>&-
}

create_keyfile() (
  local keyfile=$1 next=
  if (( dry_run )); then
    printf 'Would create a root-only random 64-byte keyfile at %s without overwriting an existing file.\n' "$keyfile"
    return
  fi
  umask 077
  if [[ ! -e "$drive_key_dir" && ! -L "$drive_key_dir" ]]; then
    install -d -o root -g root -m 0700 -- "$drive_key_dir"
  fi
  drive_key_dir_safe || die "$drive_key_dir must be a root-owned directory with mode 0700."
  [[ ! -e "$keyfile" && ! -L "$keyfile" ]] || die "Refusing to overwrite $keyfile."
  next=$(mktemp "$drive_key_dir/.family-photo-key.XXXXXX")
  trap 'rm -f -- "$next"' EXIT
  dd if=/dev/urandom of="$next" bs=64 count=1 iflag=fullblock status=none
  chown root:root -- "$next"
  chmod 0600 -- "$next"
  [[ "$(stat -c '%s' -- "$next")" == 64 ]] || die 'Could not generate a complete keyfile.'
  ln -T -- "$next" "$keyfile" || die "Refusing to overwrite $keyfile."
  drive_keyfile_safe "$keyfile" || die "Could not secure $keyfile."
)

check_keyfile_path() {
  local keyfile=$1
  if [[ -e "$drive_key_dir" || -L "$drive_key_dir" ]]; then
    drive_key_dir_safe || die "$drive_key_dir must be a root-owned directory with mode 0700."
  fi
  if [[ -e "$keyfile" || -L "$keyfile" ]]; then
    drive_keyfile_safe "$keyfile" ||
      die "Unsafe or incomplete keyfile $keyfile. Move it to a secure location before retrying."
  fi
}

keyfile_unlocks() {
  local device=$1 keyfile=$2
  drive_keyfile_safe "$keyfile" &&
    cryptsetup open --type luks2 --test-passphrase --key-file "$keyfile" -- "$device" >/dev/null 2>&1
}

add_host_key() {
  local device=$1 keyfile=$2
  if [[ ! -e "$keyfile" && ! -L "$keyfile" ]]; then
    create_keyfile "$keyfile"
  fi
  drive_keyfile_safe "$keyfile" || die "Unsafe keyfile $keyfile."
  if ! keyfile_unlocks "$device" "$keyfile"; then
    printf '%s' "$recovery" |
      cryptsetup luksAddKey --batch-mode --key-file=- -- "$device" "$keyfile"
  fi
  keyfile_unlocks "$device" "$keyfile" || die "Could not verify the keyfile for $device."
}

cleanup_mapper=
cleanup_target=
cleanup_device=
cleanup_formatted=0

add_cleanup() {
  local result=$1
  trap - EXIT
  if (( result != 0 )); then
    if [[ -n "$cleanup_mapper" ]]; then
      if mountpoint -q -- "$cleanup_target"; then
        printf 'The drive remains mounted at %s. Review it before retrying.\n' "$cleanup_target" >&2
      elif ! cryptsetup close -- "$cleanup_mapper"; then
        printf 'Could not close %s. Inspect and close it before retrying.\n' "$cleanup_mapper" >&2
      fi
    fi
    if (( cleanup_formatted )); then
      printf 'Formatting may have created a LUKS2 header on %s. No recovery slot or header has been erased.\n' \
        "$cleanup_device" >&2
      printf '%s\n' \
        'Retry with the same device, role, name and saved recovery passphrase.' \
        'If the inner filesystem was never created, verify that this is the newly formatted empty drive and initialize its unlocked mapping as ext4 before retrying. Existing LUKS filesystems are never reformatted.' >&2
    elif [[ -n "$cleanup_device" ]]; then
      printf 'Retry with %s, the same role and name, and its recovery passphrase.\n' "$cleanup_device" >&2
    fi
  fi
  exit "$result"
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
  local selected role target other row spec uuid= fs= content stamp serial confirm answer matches source
  local device disk allowed= existing=0 mounted=0 fresh=0 active=0
  local mapper mapped crypt_row luks_uuid= assigned_uuid= assigned_fs= keyfile recovery=
  local allowed_mapper=
  export -n recovery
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
  mapper="family-photo-$role-$name"
  mapped="/dev/mapper/$mapper"
  keyfile="$drive_key_dir/$mapper.key"
  [[ -z "$(drive_fstab_rows "$other")" ]] || die "The name $name is already assigned to the other role."
  check_keyfile_path "$keyfile"
  row=$(drive_fstab_rows "$target")
  crypt_row=$(drive_crypttab_rows "$mapper") || die 'Could not read crypttab.'
  content=$(disk_content "$device") || die 'Could not read device signatures.'

  case "$content" in
    crypto_LUKS)
      cryptsetup isLuks --type luks2 -- "$device" || die "$device is not a LUKS2 device."
      luks_uuid=$(cryptsetup luksUUID -- "$device") || die 'Could not read the LUKS UUID.'
      drive_uuid_valid "$luks_uuid" || die 'Invalid LUKS UUID.'
      ;;
    ''|exfat|ntfs|ext4|xfs)
      fresh=1
      fs=ext4
      ;;
    *) die "Unsupported or mixed signatures on $device: $content. Use a LUKS2 device or a blank device." ;;
  esac

  if [[ -n "$crypt_row" ]]; then
    assigned_luks_uuid=$(drive_crypttab_uuid "$mapper") ||
      die "Conflicting or unmanaged crypttab entry for $mapper."
    [[ "$assigned_luks_uuid" == "$luks_uuid" ]] ||
      die "The crypttab assignment for $mapper belongs to a different drive."
    allowed_mapper=$mapper
  fi
  crypttab_available "$device" "$mapper" "$luks_uuid" ||
    die 'The selected device is reserved by another crypttab assignment.'

  if [[ -n "$row" ]]; then
    if [[ "$content" == ext4 || "$content" == xfs ]]; then
      die 'Plain ext4/XFS is refused. Copy the data off, release the old assignment, or unassign and erase the drive with the same confirmation to encrypt it.'
    fi
    read -r spec _ assigned_fs _ <<< "$row"
    assigned_uuid=${spec#UUID=}
    [[ "$row" != *$'\n'* && "$spec" == UUID=* && "$row" == *"$fstab_options "* &&
       -n "$crypt_row" && ( "$assigned_fs" == ext4 || "$assigned_fs" == xfs ) ]] &&
      drive_uuid_valid "$assigned_uuid" ||
      die "The existing fstab assignment for $target belongs to a different or unmanaged drive."
    allowed=$target
    existing=1
  fi

  if [[ -e "$mapped" || -L "$mapped" ]]; then
    [[ -n "$allowed_mapper" ]] && drive_mapping_matches "$mapper" "$luks_uuid" "$device" ||
      die "Mapping $mapper is already in use or belongs to another device."
    active=1
  fi

  scan_usage
  disk_available "$device" "$allowed" "$allowed_mapper" "$luks_uuid" ||
    die 'Disk is in use or reserved by the system, media, swap or another mount.'
  if mountpoint -q -- "$target"; then
    (( existing )) && drive_mount_matches "$target" "$assigned_uuid" "$assigned_fs" ||
      die "$target has an unexpected mount."
    mounted=1
  fi

  if (( fresh )); then
    [[ ! -e "$keyfile" && ! -L "$keyfile" ]] ||
      die "A retained keyfile already exists at $keyfile. Store it securely elsewhere before formatting another drive with this name."
    if [[ "$content" == ext4 || "$content" == xfs ]]; then
      echo 'Plain ext4/XFS is refused. Copy the data off, or erase the drive with confirmation to encrypt it.'
      prompt answer 'Erase it and format as encrypted ext4? Type yes to proceed: '
      [[ "$answer" == yes ]] || die 'Filesystem kept. Choose a LUKS2 drive.'
    elif [[ -n "$content" ]]; then
      echo "$content is refused for both roles because it cannot provide the required Unix ownership, modes and hard links."
      prompt answer 'Erase it and format as encrypted ext4? Type yes to proceed: '
      [[ "$answer" == yes ]] || die 'Filesystem kept. Choose a LUKS2 drive.'
    fi
    serial=$(lsblk -dno SERIAL -- "$disk" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//')
    printf 'Formatting %s will erase its contents.\n' "$device"
    prompt confirm "Type the exact disk serial (${serial:-unavailable}) or device name (${device##*/}): "
    [[ "$confirm" == "${device##*/}" || ( -n "$serial" && "$confirm" == "$serial" ) ]] ||
      die 'Confirmation did not match. No format was performed.'
    command -v mkfs.ext4 >/dev/null || die 'Install e2fsprogs to format ext4.'
  fi

  if (( ! active )); then
    if (( dry_run )); then
      if (( fresh )); then
        echo 'Would generate, display on the terminal and confirm a recovery passphrase.'
      else
        echo 'Would request and verify the existing recovery passphrase on the terminal.'
      fi
    else
      read_recovery "$fresh"
      if (( ! fresh )); then
        printf '%s' "$recovery" |
          cryptsetup open --type luks2 --test-passphrase --key-file=- -- "$device" ||
          die 'The recovery passphrase did not unlock this drive.'
      fi
    fi
  elif (( ! dry_run )); then
    keyfile_unlocks "$device" "$keyfile" ||
      die "The managed mapping is open but $keyfile does not unlock it. Unmount and close the mapping, then retry with the recovery passphrase."
  fi

  prepare_parents
  if (( ! mounted )); then
    protect_underlay "$target"
    scan_usage
    disk_available "$device" "$allowed" "$allowed_mapper" "$luks_uuid" &&
      crypttab_available "$device" "$mapper" "$luks_uuid" &&
      [[ "$stamp" == "$(disk_stamp "$device")" &&
         "$content" == "$(disk_content "$device")" &&
         "$row" == "$(drive_fstab_rows "$target")" &&
         "$crypt_row" == "$(drive_crypttab_rows "$mapper")" ]] ||
      die 'The selected disk or its assignment changed. Start again.'

    if (( ! active )); then
      if (( ! dry_run )); then
        cleanup_device=$device
        cleanup_target=$target
        trap 'add_cleanup "$?"' EXIT
      fi

      if (( fresh )); then
        if (( ! dry_run )); then cleanup_formatted=1; fi
        if [[ -n "$content" ]]; then run wipefs --all -- "$device"; fi
        if (( dry_run )); then
          run cryptsetup luksFormat --type luks2 --batch-mode --key-file=- -- "$device"
          luks_uuid='<new-luks-uuid>'
        else
          printf '%s' "$recovery" |
            cryptsetup luksFormat --type luks2 --batch-mode --key-file=- -- "$device"
          luks_uuid=$(cryptsetup luksUUID -- "$device") || die 'Could not read the new LUKS UUID.'
          drive_uuid_valid "$luks_uuid" || die 'Invalid new LUKS UUID.'
        fi
      fi

      if (( dry_run )); then
        if [[ ! -e "$keyfile" ]]; then create_keyfile "$keyfile"; fi
        if (( fresh )); then
          run cryptsetup luksAddKey --batch-mode --key-file=- -- "$device" "$keyfile"
        else
          printf 'Would add %s as a LUKS key if it does not already unlock the device.\n' "$keyfile"
        fi
        run cryptsetup open --type luks2 --key-file "$keyfile" -- "$device" "$mapper"
      else
        add_host_key "$device" "$keyfile"
        unset recovery
        [[ "$stamp" == "$(disk_stamp "$device")" ]] ||
          die 'The selected disk changed before unlocking.'
        cryptsetup open --type luks2 --key-file "$keyfile" -- "$device" "$mapper"
        cleanup_mapper=$mapper
        drive_mapping_matches "$mapper" "$luks_uuid" "$device" ||
          die 'Could not verify the new mapping and its backing device.'
        scan_usage
        disk_available "$device" "$allowed" "$mapper" "$luks_uuid" ||
          die 'The unlocked drive is in use or reserved by another mount.'
      fi

      if (( fresh )); then
        run mkfs.ext4 -F -m 0 -L "${name:0:16}" -- "$mapped"
      fi
    fi

    if (( dry_run && ! active )); then
      if (( fresh )); then
        uuid='<new-filesystem-uuid>'
        fs=ext4
      elif (( existing )); then
        uuid=$assigned_uuid
        fs=$assigned_fs
        echo 'Would verify the existing inner filesystem type and UUID without formatting it.'
      else
        uuid='<existing-filesystem-uuid>'
        fs='<ext4-or-xfs>'
        echo 'Would require an existing ext4 or XFS filesystem inside the LUKS2 mapping without formatting it.'
      fi
    else
      fs=$(blkid -p -s TYPE -o value -- "$mapped") ||
        die 'Could not identify the filesystem inside the LUKS2 mapping.'
      [[ "$fs" == ext4 || "$fs" == xfs ]] ||
        die "Unsupported inner filesystem: $fs. Existing LUKS2 devices are never formatted."
      uuid=$(blkid -p -s UUID -o value -- "$mapped") ||
        die "Could not identify the $fs filesystem UUID."
      drive_uuid_valid "$uuid" || die "Could not identify the $fs filesystem UUID."
      matches=$(blkid -c /dev/null -o device -t "UUID=$uuid") || die "Cannot resolve UUID $uuid."
      [[ "$matches" != *$'\n'* && "$(realpath -- "$matches")" == "$(realpath -- "$mapped")" ]] ||
        die "UUID $uuid is not unique to $mapped."
      if (( existing )); then
        [[ "$uuid" == "$assigned_uuid" && "$fs" == "$assigned_fs" ]] ||
          die "The inner filesystem does not match the existing assignment for $target."
      fi
    fi

    if [[ -z "$crypt_row" ]]; then
      crypttab_change "$mapper" '' "$mapper UUID=$luks_uuid $keyfile $drive_crypttab_options"
    fi
    if (( ! existing )); then
      fstab_change "$target" '' "UUID=$uuid $target $fs $fstab_options 0 0"
    fi
    run mount -- "$target"
  else
    uuid=$assigned_uuid
    fs=$assigned_fs
  fi

  if (( ! dry_run )); then
    drive_mount_matches "$target" "$uuid" "$fs" ||
      die "$target did not mount with the expected LUKS2 mapping, UUID, filesystem and options."
    source=$(findmnt -rn --first-only -o SOURCE --mountpoint "$target") || die "Could not identify the device mounted at $target."
    [[ "$(realpath -- "$source")" == "$(realpath -- "$mapped")" &&
       "$stamp" == "$(disk_stamp "$device")" ]] &&
      drive_mapping_matches "$mapper" "$luks_uuid" "$device" ||
      die "The selected disk changed. Review the mount at $target before trying again."
    trap - EXIT
    cleanup_mapper=
    cleanup_device=
    cleanup_formatted=0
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
  local target photo_row backup_row row spec fs confirm uuid mapper crypt_row luks_uuid keyfile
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
  mapper=$(drive_mapper_for_target "$target") || die 'Invalid mapper name.'
  keyfile="$drive_key_dir/$mapper.key"
  crypt_row=$(drive_crypttab_rows "$mapper") || die 'Could not read crypttab.'
  luks_uuid=$(drive_crypttab_uuid "$mapper") || die "$target has no valid managed crypttab assignment."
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
  if [[ -e "/dev/mapper/$mapper" || -L "/dev/mapper/$mapper" ]]; then
    drive_mapping_matches "$mapper" "$luks_uuid" ||
      die "$mapper has an unexpected backing device."
    [[ "$(blkid -p -s UUID -o value -- "/dev/mapper/$mapper")" == "$uuid" ]] ||
      die "$mapper has an unexpected inner filesystem UUID."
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
  if [[ -e "/dev/mapper/$mapper" || -L "/dev/mapper/$mapper" ]]; then
    drive_mapping_matches "$mapper" "$luks_uuid" ||
      die "$mapper changed before removal."
    run cryptsetup close -- "$mapper"
  fi
  if (( ! dry_run )); then drive_underlay_safe "$target" || protect_underlay "$target"; fi
  fstab_change "$target" "$row" ''
  crypttab_change "$mapper" "$crypt_row" ''
  reload_units
  if (( ! dry_run )); then printf 'Removed the host assignment for %s.\n' "$target"; fi
  printf 'Retained keyfile: %s\n' "$keyfile"
}

case "$action" in
  add) add_drive ;;
  prepare) prepare_parents; reload_units ;;
  remove) remove_drive ;;
  status) show_status ;;
esac
