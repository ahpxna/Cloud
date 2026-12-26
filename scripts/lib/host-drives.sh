#!/usr/bin/env bash

drive_key_dir=/etc/cryptsetup-keys.d
drive_crypttab_options=luks,nofail,x-systemd.device-timeout=10s

load_host_drives() {
  load_dotenv "$repo_root/.env" PHOTO_UID PHOTO_GID PHOTO_MEDIA_HOST_ROOT \
    PHOTO_VOLUMES_HOST_ROOT PHOTO_BACKUP_HOST_ROOT PHOTO_VOLUMES_PROPAGATION || return

  photo_uid=${PHOTO_UID:-1000}
  photo_gid=${PHOTO_GID:-1000}
  local id root
  for id in "$photo_uid" "$photo_gid"; do
    [[ "$id" =~ ^[1-9][0-9]{0,9}$ ]] && (( id < 4294967295 )) || {
      echo 'Set PHOTO_UID and PHOTO_GID to nonzero numeric IDs.' >&2
      return 1
    }
  done
  [[ "${PHOTO_VOLUMES_PROPAGATION:-}" == rslave ]] || {
    echo 'Set PHOTO_VOLUMES_PROPAGATION=rslave for the Linux host.' >&2
    return 1
  }
  local photos="${PHOTO_VOLUMES_HOST_ROOT:-./.data/volumes}"
  local backups="${PHOTO_BACKUP_HOST_ROOT:-./.data/backup}"
  local media="${PHOTO_MEDIA_HOST_ROOT:-./.data/media}"
  photo_parent=$(realpath -ms -- "$photos") || return
  backup_parent=$(realpath -ms -- "$backups") || return
  media_root=$(realpath -m -- "$media") || return
  for root in "$photo_parent" "$backup_parent"; do
    if [[ ! "$root" =~ ^/[a-zA-Z0-9_./-]+$ || "$root" != "$(realpath -m -- "$root")" ||
          "$root" == "$media_root" || "$root" == "$media_root/"* || "$media_root" == "$root/"* ]]; then
      echo "Drive parents must be plain paths separate from the main media root ($root)." >&2
      return 1
    fi
  done
  if [[ "$photo_parent" == "$backup_parent" || "$photo_parent" == "$backup_parent/"* ||
        "$backup_parent" == "$photo_parent/"* ]]; then
    echo 'The photo and backup drive parents must be separate directories.' >&2
    return 1
  fi
}

drive_name_valid() { [[ "$1" =~ ^[a-z0-9][a-z0-9-]{0,30}$ ]]; }

drive_uuid_valid() {
  [[ "$1" =~ ^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$ ]]
}

drive_parent_safe() {
  local dir=$1 uid mode
  while [[ "$dir" != / ]]; do
    if [[ -e "$dir" || -L "$dir" ]]; then
      [[ -d "$dir" && ! -L "$dir" ]] || return 1
      read -r uid mode < <(stat -c '%u %a' -- "$dir") || return 1
      [[ "$uid" == 0 ]] && (( (8#$mode & 022) == 0 )) || return 1
    fi
    dir=$(dirname -- "$dir")
  done
}

drive_parent_shared() {
  local propagation
  propagation=$(findmnt -rn --first-only -o PROPAGATION --mountpoint "$1") || return 1
  [[ ",$propagation," == *,shared,* ]]
}

drive_underlay_safe() {
  local contents
  [[ -d "$1" && ! -L "$1" ]] && ! mountpoint -q -- "$1" &&
    [[ "$(stat -c '%u:%g:%a' -- "$1")" == 0:0:0 ]] || return 1
  contents=$(find "$1" -mindepth 1 -maxdepth 1 -print -quit) || return 1
  [[ -z "$contents" ]]
}

drive_mapper_for_target() {
  local target=$1 name=${1##*/} role
  drive_name_valid "$name" || return 1
  case "${target%/*}" in
    "$photo_parent") role=photos ;;
    "$backup_parent") role=backup ;;
    *) return 1 ;;
  esac
  printf 'family-photo-%s-%s\n' "$role" "$name"
}

drive_key_dir_safe() {
  [[ -d "$drive_key_dir" && ! -L "$drive_key_dir" &&
     "$(stat -c '%u:%g:%a' -- "$drive_key_dir")" == 0:0:700 ]] &&
    drive_parent_safe "$drive_key_dir"
}

drive_keyfile_safe() {
  local keyfile=$1
  drive_key_dir_safe &&
    [[ "${keyfile%/*}" == "$drive_key_dir" &&
       -f "$keyfile" && ! -L "$keyfile" &&
       "$(stat -c '%u:%g:%a:%s' -- "$keyfile")" == 0:0:600:64 ]]
}

drive_crypttab_safe() {
  local uid mode
  [[ ! -L /etc/crypttab ]] || return 1
  [[ -e /etc/crypttab ]] || return 0
  [[ -f /etc/crypttab ]] || return 1
  read -r uid mode < <(stat -c '%u %a' -- /etc/crypttab) || return 1
  [[ "$uid" == 0 ]] && (( (8#$mode & 022) == 0 ))
}

drive_crypttab_rows() {
  drive_crypttab_safe || return 1
  [[ -f /etc/crypttab ]] || return 0
  awk -v mapper="$1" '$1 !~ /^#/ && $1 == mapper {print}' /etc/crypttab
}

drive_crypttab_uuid() {
  local mapper=$1 row name spec keyfile options extra uuid
  row=$(drive_crypttab_rows "$mapper") || return 1
  [[ -n "$row" && "$row" != *$'\n'* ]] || return 1
  read -r name spec keyfile options extra <<< "$row"
  uuid=${spec#UUID=}
  [[ "$name" == "$mapper" && "$spec" == UUID=* &&
     "$keyfile" == "$drive_key_dir/$mapper.key" &&
     "$options" == "$drive_crypttab_options" && -z "$extra" ]] &&
    drive_uuid_valid "$uuid" || return 1
  awk -v uuid="$uuid" -v mapper="$mapper" '
    $1 !~ /^#/ && $1 != mapper && tolower($2) == tolower("UUID=" uuid) {found=1}
    END {exit found}
  ' /etc/crypttab || return 1
  printf '%s\n' "$uuid"
}

drive_luks_backing() {
  local mapper=$1 required_type=${2:-} mapped status type backing fstype
  mapped="/dev/mapper/$mapper"
  [[ -b "$mapped" && "$(lsblk -dnro TYPE -- "$mapped")" == crypt ]] || return 1
  status=$(LC_ALL=C cryptsetup status -- "$mapper" 2>/dev/null) || return 1
  type=$(awk '$1 == "type:" {print $2}' <<< "$status") || return 1
  if [[ -n "$required_type" ]]; then
    [[ "$type" == "$required_type" ]] || return 1
  else
    [[ "$type" == LUKS1 || "$type" == LUKS2 ]] || return 1
  fi
  backing=$(sed -n 's/^[[:space:]]*device:[[:space:]]*//p' <<< "$status") || return 1
  [[ "$backing" == /dev/* && "$backing" != *$'\n'* && -b "$backing" ]] || return 1
  backing=$(realpath -- "$backing") || return 1
  fstype=$(blkid -p -s TYPE -o value -- "$backing") || return 1
  [[ "$fstype" == crypto_LUKS ]] || return 1
  case "$type" in
    LUKS1) cryptsetup isLuks --type luks1 -- "$backing" || return 1 ;;
    LUKS2) cryptsetup isLuks --type luks2 -- "$backing" || return 1 ;;
    *) return 1 ;;
  esac
  printf '%s\n' "$backing"
}

drive_mapping_matches() {
  local mapper=$1 uuid=$2 expected=${3:-} backing actual
  drive_uuid_valid "$uuid" || return 1
  backing=$(drive_luks_backing "$mapper" LUKS2) || return 1
  actual=$(cryptsetup luksUUID -- "$backing") || return 1
  [[ "$actual" == "$uuid" ]] || return 1
  if [[ -n "$expected" ]]; then
    [[ "$backing" == "$(realpath -- "$expected")" ]] || return 1
  fi
}

drive_mount_matches() {
  local path=$1 uuid=$2 fs=$3 source root fstype options option mapper luks_uuid
  [[ ! -L "$path" && ( "$fs" == ext4 || "$fs" == xfs ) ]] || return 1
  mapper=$(drive_mapper_for_target "$path") || return 1
  luks_uuid=$(drive_crypttab_uuid "$mapper") || return 1
  drive_mapping_matches "$mapper" "$luks_uuid" || return 1
  read -r source root fstype options < <(
    findmnt -rn --first-only -o SOURCE,FSROOT,FSTYPE,VFS-OPTIONS --mountpoint "$path"
  ) || return 1
  [[ -b "$source" && "$root" == / && "$fstype" == "$fs" ]] || return 1
  [[ "$(realpath -- "$source")" == "$(realpath -- "/dev/mapper/$mapper")" ]] || return 1
  [[ "$(blkid -p -s UUID -o value -- "$source")" == "$uuid" ]] || return 1
  for option in rw noatime nosuid nodev noexec; do
    [[ ",$options," == *",$option,"* ]] || return 1
  done
}

# Every backing branch must reach an active LUKS mapping.
drive_device_on_luks() {
  local source=$1 visited=${2:-} kname type mapper slave parent found=0
  [[ -b "$source" ]] || return 1
  kname=$(lsblk -dnro KNAME -- "$source") || return 1
  type=$(lsblk -dnro TYPE -- "$source") || return 1
  [[ -n "$kname" && "$kname" != *$'\n'* &&
     -d "/sys/class/block/$kname" &&
     ",$visited," != *",$kname,"* ]] || return 1
  visited="$visited,$kname"
  if [[ "$type" == crypt ]]; then
    mapper=$(cat "/sys/class/block/$kname/dm/name") || return 1
    [[ -n "$mapper" && -b "/dev/mapper/$mapper" &&
       "$(realpath -- "$source")" == "$(realpath -- "/dev/mapper/$mapper")" ]] || return 1
    drive_luks_backing "$mapper" >/dev/null
    return
  fi
  for slave in "/sys/class/block/$kname/slaves/"*; do
    [[ -e "$slave" ]] || continue
    found=1
    drive_device_on_luks "/dev/${slave##*/}" "$visited" || return 1
  done
  if (( found )); then return 0; fi
  if [[ "$type" == part ]]; then
    parent=$(lsblk -dnrpo PKNAME -- "$source") || return 1
    [[ -n "$parent" && "$parent" != *$'\n'* ]] || return 1
    drive_device_on_luks "$parent" "$visited"
    return
  fi
  return 1
}

drive_path_source() {
  local path source
  path=$(realpath -m -- "$1") || return 1
  while [[ ! -e "$path" ]]; do
    [[ "$path" != / ]] || return 1
    path=$(dirname -- "$path") || return 1
  done
  source=$(findmnt -rn --first-only --nofsroot -o SOURCE --target "$path") || return 1
  printf -v source '%b' "$source"
  [[ -b "$source" ]] || return 1
  printf '%s\n' "$source"
}

drive_path_on_luks() {
  local source
  source=$(drive_path_source "$1") || return 1
  drive_device_on_luks "$source"
}

drive_fstab_rows() {
  awk -v target="$1" '$1 !~ /^#/ && $2 == target {print}' /etc/fstab
}

drive_fstab_children() {
  awk -v prefix="$1/" '
    $1 !~ /^#/ && index($2,prefix)==1 && substr($2,length(prefix)+1) !~ /\// {print}
  ' /etc/fstab
}
