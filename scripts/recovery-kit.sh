#!/usr/bin/env bash
set +x
set -euo pipefail
umask 077

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"
source scripts/lib/load-env.sh
env_file="${RESTORE_ENV_FILE:-$repo_root/.env}"
load_dotenv "${RESTORE_ENV_FILE:-$repo_root/.env}"

set +a
while IFS= read -r exported_name; do
    export -n "$exported_name"
done < <(compgen -e)

umask 077
unset GLOBIGNORE
shopt -s dotglob nullglob
shopt -u failglob

tmp_dir=""
tty_open=0

cleanup() {
    if [[ "$tty_open" == 1 ]]; then
        printf '\033[3J\033[2J\033[H' >&3 || :
    fi
    if [[ -n "$tmp_dir" ]]; then
        rm -rf -- "$tmp_dir"
    fi
}

trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

die() {
    printf 'Error: %s\n' "$*" >&2
    exit 1
}

usage() {
    printf '%s\n' \
        'Usage:' \
        '  scripts/recovery-kit.sh create [--quiet]' \
        '  scripts/recovery-kit.sh open KIT CODE_FILE OUTPUT_DIR' >&2
    exit 2
}

absolute_path() {
    case "$1" in
        /*) printf '%s\n' "$1" ;;
        *)  printf '%s/%s\n' "$repo_root" "$1" ;;
    esac
}

directory_path() {
    local path
    path="$(absolute_path "$1")"
    while [[ "$path" != / && "$path" == */ ]]; do
        path="${path%/}"
    done
    printf '%s\n' "$path"
}

env_file="$(absolute_path "$env_file")"
media_key="$(absolute_path "${MEDIA_KEY_HOST_PATH:-./.data/secrets/media-key}")"
manifest_key="$(absolute_path "${MANIFEST_KEY_HOST_PATH:-./.data/secrets/manifest-ed25519.pem}")"
manifest_public="$(absolute_path "${MANIFEST_PUBLIC_KEY_HOST_PATH:-./.data/secrets/manifest-ed25519-public.pem}")"
manifest_keyring="$(directory_path "${MANIFEST_PUBLIC_KEYRING_HOST_PATH:-./.data/secrets/manifest-public-keyring}")"
rclone_config="$(directory_path "${BACKUP_RCLONE_CONFIG_DIR:-./.data/secrets/backup-rclone}")"
password_file="$(absolute_path "${BACKUP_PASSWORD_HOST_PATH:-./.data/secrets/restic-password}")"
kit_dir="$(directory_path "${RECOVERY_KIT_DIR:-./.data/recovery-kit}")"

select_checksum_tool() {
    if command -v sha256sum >/dev/null 2>&1; then
        checksum_tool=sha256sum
    elif command -v shasum >/dev/null 2>&1; then
        checksum_tool=shasum
    else
        die "sha256sum or shasum is required."
    fi
}

require_file() {
    [[ -f "$1" && -r "$1" ]] || die "Missing or unreadable required file: $1"
}

require_directory() {
    [[ -d "$1" && -r "$1" && -x "$1" ]] ||
        die "Missing or unreadable required directory: $1"
}

require_plain_file() {
    [[ -f "$1" && ! -L "$1" ]]
}

require_plain_directory() {
    [[ -d "$1" && ! -L "$1" ]]
}

empty_directory() {
    local entry

    require_plain_directory "$1" || return 1

    for entry in "$1"/*; do
        return 1
    done

    return 0
}

safe_member_name() {
    local name="${1%/}"

    [[ -n "$name" ]] || return 1
    [[ "$name" != /* ]] || return 1
    [[ "$name" != *..* ]] || return 1
    [[ "$name" != *\\* ]] || return 1
    [[ "$name" != *//* ]] || return 1
    [[ "$name" != *[[:cntrl:]]* ]] || return 1
    [[ "/$name/" != */./* ]] || return 1

    case "$name" in
        env|media-key|manifest-key.pem|manifest-public.pem|SHA256SUMS)
            return 0
            ;;
        manifest-public-keyring|manifest-public-keyring/*)
            return 0
            ;;
        backup-rclone|backup-rclone/*)
            return 0
            ;;
        *)
            return 1
            ;;
    esac
}

private_tree() {
    local path="$1"
    local entry

    [[ ! -L "$path" ]] || return 1

    if [[ -d "$path" ]]; then
        chmod 0700 "$path" || return 1

        for entry in "$path"/*; do
            private_tree "$entry" || return 1
        done
    elif [[ -f "$path" ]]; then
        chmod 0600 "$path" || return 1
    else
        return 1
    fi
}

checksum_file() {
    local result digest

    case "$checksum_tool" in
        sha256sum)
            result="$(sha256sum < "$1")" || return 1
            ;;
        shasum)
            result="$(shasum -a 256 < "$1")" || return 1
            ;;
        *)
            return 1
            ;;
    esac

    digest="${result%% *}"

    [[ "${#digest}" == 64 ]] || return 1
    [[ "$digest" != *[!0123456789abcdef]* ]] || return 1

    printf '%s  %s\n' "$digest" "$1"
}

checksum_tree() {
    local path="$1"
    local entry

    safe_member_name "$path" || return 1
    [[ ! -L "$path" ]] || return 1

    if [[ -d "$path" ]]; then
        for entry in "$path"/*; do
            checksum_tree "$entry" || return 1
        done
    elif [[ -f "$path" ]]; then
        checksum_file "$path" || return 1
    else
        return 1
    fi
}

write_checksums() (
    export LC_ALL=C
    local entry

    cd "$1" || return 1

    for entry in *; do
        case "$entry" in
            env|media-key|manifest-key.pem|manifest-public.pem|\
            manifest-public-keyring|backup-rclone|SHA256SUMS)
                ;;
            *)
                return 1
                ;;
        esac
    done

    for entry in env media-key manifest-key.pem manifest-public.pem; do
        require_plain_file "$entry" || return 1
        checksum_tree "$entry" || return 1
    done

    require_plain_directory manifest-public-keyring || return 1
    checksum_tree manifest-public-keyring || return 1

    if [[ -e backup-rclone || -L backup-rclone ]]; then
        require_plain_directory backup-rclone || return 1
        checksum_tree backup-rclone || return 1
    fi
)

verify_checksums() {
    local directory="$1"

    require_plain_file "$directory/SHA256SUMS" || return 1
    write_checksums "$directory" > "$tmp_dir/computed-sums" || return 1
    cmp -s "$directory/SHA256SUMS" "$tmp_dir/computed-sums"
}

encrypt_archive() {
    openssl enc -aes-256-cbc \
        -pbkdf2 -iter 600000 -salt \
        -pass "file:$1" \
        -in "$2" \
        -out "$3" \
        2>/dev/null
}

decrypt_archive() {
    openssl enc -d -aes-256-cbc \
        -pbkdf2 -iter 600000 -salt \
        -pass "file:$1" \
        -in "$2" \
        -out "$3" \
        2>/dev/null
}

check_archive() {
    local archive="$1"
    local name line
    local names=0
    local types=0

    LC_ALL=C tar -P -tf "$archive" \
        > "$tmp_dir/tar-names" 2>/dev/null || return 1

    LC_ALL=C tar -P -tvf "$archive" \
        > "$tmp_dir/tar-types" 2>/dev/null || return 1

    while IFS= read -r name || [[ -n "$name" ]]; do
        safe_member_name "$name" || return 1
        names=$((names + 1))
    done < "$tmp_dir/tar-names"

    while IFS= read -r line || [[ -n "$line" ]]; do
        case "$line" in
            -*|d*)
                types=$((types + 1))
                ;;
            *)
                return 1
                ;;
        esac
    done < "$tmp_dir/tar-types"

    [[ "$names" -gt 0 && "$names" -eq "$types" ]]
}

confirm_recovery_code() {
    local recovery_code=""
    local answer=""
    local expected

    { exec 3<>/dev/tty; } 2>/dev/null ||
        die "A terminal is required for confirmation. The kit remains unconfirmed."

    tty_open=1

    IFS= read -r recovery_code < "$password_file" ||
        [[ -n "$recovery_code" ]] ||
        die "Cannot read the recovery code."

    [[ -n "$recovery_code" ]] || die "The recovery code is empty."

    if [[ "${#recovery_code}" -gt 8 ]]; then
        expected="${recovery_code: -8}"
    else
        expected="$recovery_code"
    fi

    printf '\n%s\n\n' 'MÃ KHÔI PHỤC — HÃY LƯU GIỮ AN TOÀN' >&3
    printf '%s\n\n' "$recovery_code" >&3
    printf '%s\n' \
        'Mã duy nhất này mở được mọi bản sao lưu và bộ khôi phục bên trong.' \
        'Hãy lưu mã trong trình quản lý mật khẩu và ghi ra giấy,' \
        'cất giữ ở nơi an toàn, cách xa máy chủ.' \
        'Bất kỳ ai có mã này đều có thể mở các bản sao lưu.' >&3

    while :; do
        printf '\n%s' \
            'Nhập lại 8 ký tự cuối (hoặc toàn bộ nếu mã ngắn hơn): ' >&3

        if ! IFS= read -r -s answer <&3; then
            printf '\n' >&3
            die "Confirmation cancelled. The kit remains unconfirmed."
        fi

        printf '\n' >&3

        if [[ "$answer" == "$expected" ]]; then
            break
        fi

        answer=""
        printf '%s\n' 'Không khớp. Vui lòng thử lại.' >&3
    done

    unset recovery_code expected answer

    date -u '+%Y-%m-%dT%H:%M:%SZ' > "$tmp_dir/recovery-kit.confirmed"
    chmod 0600 "$tmp_dir/recovery-kit.confirmed"

    mv -f -- "$tmp_dir/recovery-kit.confirmed" \
        "$kit_dir/recovery-kit.confirmed"

    printf '\033[3J\033[2J\033[H' >&3
    exec 3>&-
    tty_open=0
}

create_kit() {
    local quiet="$1"
    local staging archive encrypted roundtrip
    local destination confirmed
    local -a members

    require_file "$env_file"
    require_file "$media_key"
    require_file "$manifest_key"
    require_file "$manifest_public"
    require_directory "$manifest_keyring"
    require_file "$password_file"

    if [[ -e "$rclone_config" || -L "$rclone_config" ]]; then
        require_directory "$rclone_config"
    fi

    [[ ! -L "$kit_dir" ]] ||
        die "Recovery kit directory must not be a symbolic link."

    mkdir -p -- "$kit_dir"
    require_plain_directory "$kit_dir" ||
        die "Invalid recovery kit directory."
    chmod 0700 "$kit_dir"

    destination="$kit_dir/recovery-kit.enc"
    confirmed="$kit_dir/recovery-kit.confirmed"

    if [[ -e "$destination" || -L "$destination" ]]; then
        require_plain_file "$destination" ||
            die "Invalid recovery kit destination."
    fi

    if [[ -e "$confirmed" || -L "$confirmed" ]]; then
        require_plain_file "$confirmed" ||
            die "Invalid confirmation file."
    fi

    tmp_dir="$(mktemp -d "$kit_dir/.recovery-kit.XXXXXXXX")"
    chmod 0700 "$tmp_dir"

    staging="$tmp_dir/payload"
    archive="$tmp_dir/payload.tar"
    encrypted="$tmp_dir/recovery-kit.enc"
    roundtrip="$tmp_dir/roundtrip.tar"

    mkdir "$staging"
    mkdir "$staging/manifest-public-keyring"

    cp -- "$env_file" "$staging/env"
    cp -- "$media_key" "$staging/media-key"
    cp -- "$manifest_key" "$staging/manifest-key.pem"
    cp -- "$manifest_public" "$staging/manifest-public.pem"

    cp -RP -- "$manifest_keyring/." \
        "$staging/manifest-public-keyring/"

    members=(
        env
        media-key
        manifest-key.pem
        manifest-public.pem
        manifest-public-keyring
    )

    if [[ -d "$rclone_config" ]]; then
        mkdir "$staging/backup-rclone"
        cp -RP -- "$rclone_config/." "$staging/backup-rclone/"
        members+=(backup-rclone)
    fi

    private_tree "$staging" ||
        die "Recovery payload contains unsupported files."

    write_checksums "$staging" > "$staging/SHA256SUMS" ||
        die "Cannot generate recovery payload checksums."

    chmod 0600 "$staging/SHA256SUMS"
    members+=(SHA256SUMS)

    COPYFILE_DISABLE=1 tar --format ustar -cf "$archive" \
        -C "$staging" "${members[@]}" ||
        die "Cannot create recovery archive."

    check_archive "$archive" ||
        die "Recovery archive contains invalid members."

    encrypt_archive "$password_file" "$archive" "$encrypted" ||
        die "Recovery kit encryption failed."

    chmod 0600 "$encrypted"

    decrypt_archive "$password_file" "$encrypted" "$roundtrip" ||
        die "Recovery kit verification failed."

    cmp -s "$archive" "$roundtrip" ||
        die "Recovery kit round-trip comparison failed."

    if [[ ! -e "$destination" ]] ||
        ! decrypt_archive "$password_file" "$destination" "$roundtrip" ||
        ! check_archive "$roundtrip"; then
        rm -f -- "$confirmed"
    fi
    mv -f -- "$encrypted" "$destination"

    if [[ "$quiet" != 1 ]]; then
        confirm_recovery_code
    fi
}

print_restore_paths() {
    local output="$1"

    printf '%s\n' 'Recovery kit extracted and verified.'

    printf '%s -> %s\n' \
        "$output/env" "$env_file" \
        "$output/media-key" "$media_key" \
        "$output/manifest-key.pem" "$manifest_key" \
        "$output/manifest-public.pem" "$manifest_public" \
        "$output/manifest-public-keyring/" "$manifest_keyring/"

    if [[ -d "$output/backup-rclone" ]]; then
        printf '%s -> %s\n' \
            "$output/backup-rclone/" "$rclone_config/"
    fi

    printf 'Checksum manifest: %s/SHA256SUMS\n' "$output"
}

open_kit() {
    local kit code_file output
    local archive staging temp_parent

    kit="$(absolute_path "$1")"
    code_file="$(absolute_path "$2")"
    output="$(directory_path "$3")"

    require_file "$kit"
    require_file "$code_file"

    [[ ! -L "$output" ]] ||
        die "Output directory must not be a symbolic link."

    if [[ -e "$output" ]]; then
        empty_directory "$output" ||
            die "Output directory must be empty."
    fi

    temp_parent="$(directory_path "${TMPDIR:-/tmp}")"
    tmp_dir="$(mktemp -d "$temp_parent/recovery-kit.XXXXXXXX")"
    chmod 0700 "$tmp_dir"

    archive="$tmp_dir/payload.tar"
    staging="$tmp_dir/payload"

    mkdir "$staging"

    decrypt_archive "$code_file" "$kit" "$archive" ||
        die "Wrong recovery code or invalid recovery kit."

    check_archive "$archive" ||
        die "Wrong recovery code or invalid recovery kit."

    tar --no-same-owner --no-same-permissions \
        -xf "$archive" -C "$staging" 2>/dev/null ||
        die "Cannot extract recovery archive."

    private_tree "$staging" ||
        die "Recovery archive contains unsupported files."

    verify_checksums "$staging" ||
        die "Recovery kit checksum verification failed."

    [[ ! -L "$output" ]] ||
        die "Output directory must not be a symbolic link."

    if [[ -e "$output" ]]; then
        empty_directory "$output" ||
            die "Output directory must be empty."
    else
        mkdir -p -- "$output"
    fi

    require_plain_directory "$output" ||
        die "Invalid output directory."

    chmod 0700 "$output"

    cp -RP -- "$staging/." "$output/"
    private_tree "$output" ||
        die "Cannot secure extracted recovery files."

    verify_checksums "$output" ||
        die "Extracted recovery files failed checksum verification."

    print_restore_paths "$output"
}

case "${1:-}" in
    create)
        case "$#" in
            1)
                select_checksum_tool
                create_kit 0
                ;;
            2)
                [[ "$2" == --quiet ]] || usage
                select_checksum_tool
                create_kit 1
                ;;
            *)
                usage
                ;;
        esac
        ;;
    open)
        [[ "$#" == 4 ]] || usage
        [[ -n "$2" && -n "$3" && -n "$4" ]] || usage
        select_checksum_tool
        open_kit "$2" "$3" "$4"
        ;;
    *)
        usage
        ;;
esac
