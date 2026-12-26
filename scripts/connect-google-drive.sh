#!/usr/bin/env bash
set -euo pipefail
umask 077

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"
source "$repo_root/scripts/lib/load-env.sh"
load_dotenv "$repo_root/.env" BACKUP_RCLONE_CONFIG_DIR
command -v rclone >/dev/null || { echo 'Host rclone is required.' >&2; exit 2; }

case "${1:-}" in
  "") local_browser=true ;;
  --headless) local_browser=false ;;
  *) echo 'Usage: connect-google-drive.sh [--headless]' >&2; exit 2 ;;
esac

config_dir="${BACKUP_RCLONE_CONFIG_DIR:-./.data/secrets/backup-rclone}"
config="$config_dir/rclone.conf"
mkdir -p "$config_dir"
[[ ! -L "$config_dir" && ! -L "$config" && ( ! -e "$config" || -f "$config" ) ]] || {
  echo 'The rclone config must be a regular file in a private directory.' >&2; exit 2;
}
chmod 700 "$config_dir"
if [[ -f "$config" ]]; then chmod 600 "$config"; fi

if [[ "$local_browser" == false ]]; then
  [[ -t 0 ]] || { echo 'Headless authorization requires an interactive terminal.' >&2; exit 2; }
  terminal_settings="$(stty -g)"
  trap 'stty "$terminal_settings"' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  echo 'Follow the rclone authorize prompt on a computer with a browser. Pasted input is hidden.'
  stty -echo
fi
rclone --config "$config" config create gdrive drive scope=drive.file config_is_local="$local_browser" --no-output
chmod 600 "$config"
if ! rclone --config "$config" lsf --max-depth 1 gdrive: >/dev/null 2>&1; then
  echo 'Google Drive authorization could not be verified.' >&2
  exit 1
fi
echo 'Google Drive is connected. Enable it in the admin panel.'
