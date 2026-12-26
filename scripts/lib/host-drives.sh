#!/usr/bin/env bash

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

drive_mount_matches() {
  local path=$1 uuid=$2 fs=$3 source root fstype options option
  [[ ! -L "$path" ]] || return 1
  read -r source root fstype options < <(
    findmnt -rn --first-only -o SOURCE,FSROOT,FSTYPE,VFS-OPTIONS --mountpoint "$path"
  ) || return 1
  [[ -b "$source" && "$root" == / && "$fstype" == "$fs" ]] || return 1
  [[ "$(blkid -p -s UUID -o value -- "$source")" == "$uuid" ]] || return 1
  for option in rw noatime nosuid nodev noexec; do
    [[ ",$options," == *",$option,"* ]] || return 1
  done
}

drive_fstab_rows() {
  awk -v target="$1" '$1 !~ /^#/ && $2 == target {print}' /etc/fstab
}

drive_fstab_children() {
  awk -v prefix="$1/" '
    $1 !~ /^#/ && index($2,prefix)==1 && substr($2,length(prefix)+1) !~ /\// {print}
  ' /etc/fstab
}
