#!/usr/bin/env bash
# Shared snapshot layout and full-byte/signature checks. Caller supplies
# restore_query(SQL), target, and repo_root; failures propagate under set -e.

restore_snapshot() {
  local destination="${RESTORE_DESTINATION:-folder}" location="${RESTORE_FOLDER_LOCATION:-}"
  local root requested
  export RESTIC_PASSWORD_FILE="${BACKUP_PASSWORD_HOST_PATH:-./.data/secrets/restic-password}"
  [[ -r "$RESTIC_PASSWORD_FILE" ]] || { echo 'Backup password file is unreadable.' >&2; return 1; }
  case "$destination" in
    folder)
      root="${PHOTO_BACKUP_HOST_ROOT:-./.data/backup}"
      [[ -z "$location" || "$location" =~ ^[a-z0-9][a-z0-9-]{0,30}$ ]] || {
        echo 'Invalid backup folder location.' >&2; return 1;
      }
      export RESTIC_REPOSITORY="$root${location:+/$location}/family-photo-cloud"
      ;;
    gdrive)
      export RCLONE_CONFIG="${BACKUP_RCLONE_CONFIG_DIR:-./.data/secrets/backup-rclone}/rclone.conf"
      export RESTIC_REPOSITORY=rclone:gdrive:family-photo-cloud
      ;;
    *) echo 'Set RESTORE_DESTINATION to folder or gdrive.' >&2; return 1 ;;
  esac
  requested="${RESTORE_SNAPSHOT:-latest}"
  [[ "$requested" == latest || "$requested" =~ ^[a-f0-9]{8,64}$ ]] || {
    echo 'Invalid backup snapshot ID.' >&2; return 1;
  }
  local -a selection=()
  if [[ "$requested" == latest ]]; then selection=(--group-by= --latest 1); fi
  snapshot="$(restic snapshots --json --tag family-photo-cloud-v2 ${selection[@]+"${selection[@]}"} |
    jq -er --arg id "$requested" 'map(select($id == "latest" or (.id | startswith($id)))) | select(length == 1) | .[0].id')" || {
    echo 'A matching completed backup snapshot was not found.' >&2; return 1;
  }
  echo "Restoring snapshot $snapshot into $target"
  restic restore "$snapshot" --target "$target"
  local work="$target/backup-work/$destination/current"
  dump="$work/postgres.dump"
  inventory="$work/inventory.tsv"
  [[ -s "$dump" && -f "$inventory" && -f "$work/postgres.sha256" ]] || {
    echo 'The backup archive or inventory is missing.' >&2; return 1;
  }
  [[ "$(sha256sum "$dump" | awk '{print $1}')" == "$(cat "$work/postgres.sha256")" ]] || {
    echo 'The database archive failed SHA-256 verification.' >&2; return 1;
  }
}

restore_verify() {
  local id storage_key expected_hex expected_size source path actual_hex actual_size
  local uuid='[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}'
  local drive='[a-z0-9][a-z0-9-]{0,30}'
  local prefix
  restore_query "SELECT id, storage_key, encode(stored_sha256,'hex'), stored_size
    FROM assets WHERE deleted_at IS NULL ORDER BY id" > "$target/asset-rows.tsv"
  cut -f 1-4 "$inventory" > "$target/inventory-rows.tsv"
  cmp -s "$target/asset-rows.tsv" "$target/inventory-rows.tsv" || {
    echo 'Original inventory differs from the restored database.' >&2; return 1;
  }
  media_root="$target/recovered-media"
  mkdir -m 700 "$media_root"
  checked=0
  omitted=0
  : > "$target/omitted-ids.tsv"
  while IFS=$'\t' read -r id storage_key expected_hex expected_size source; do
    [[ "$id" =~ ^$uuid$ && "$expected_hex" =~ ^[a-f0-9]{64}$ &&
       "$storage_key" =~ ^originals/$uuid/([a-f0-9]{2})/([a-f0-9]{64})$ &&
       "${BASH_REMATCH[2]}" == "${BASH_REMATCH[3]:0:2}" && "$expected_size" =~ ^[1-9][0-9]*$ ]] || {
      echo 'Invalid original inventory entry.' >&2; return 1;
    }
    if [[ "$source" == '-' ]]; then
      printf '%s\n' "$id" >> "$target/omitted-ids.tsv"
      omitted=$((omitted + 1))
      continue
    fi
    prefix="${source%/"$storage_key"}"
    [[ "$prefix/$storage_key" == "$source" &&
       ( "$prefix" == /srv/media || "$prefix" =~ ^/srv/volumes/$drive$ ) ]] || {
      echo 'Invalid original source path.' >&2; return 1;
    }
    path="$(realpath "$target$source")"
    [[ "$path" == "$target$source" && -f "$path" ]] || {
      echo 'A restored original is missing or has an unsafe path.' >&2; return 1;
    }
    actual_size="$(wc -c < "$path" | tr -d '[:space:]')"
    actual_hex="$(sha256sum "$path" | awk '{print $1}')"
    [[ "$actual_size" == "$expected_size" && "$actual_hex" == "$expected_hex" ]] || {
      echo 'A restored original failed its size or SHA-256 check.' >&2; return 1;
    }
    mkdir -p "$media_root/$(dirname "$storage_key")"
    install -m 600 "$path" "$media_root/$storage_key"
    checked=$((checked + 1))
  done < "$inventory"

  asset_count="$(restore_query "SELECT count(*) FROM assets WHERE deleted_at IS NULL")"
  manifest_count="$(restore_query "SELECT count(*) FROM signed_manifests")"
  manifests_verified=0
  if [[ "$manifest_count" != "0" ]]; then
    keyring_path="$target/run/trust/manifest-public-keyring"
    restored_manifest_root="$target/manifests"
    # A disaster drill must not silently depend on the live host's trust directory.
    # Restore the backed-up public keyring, then authenticate it against a small
    # operator-held fingerprint file that is deliberately kept outside restic.
    : "${MANIFEST_TRUST_FINGERPRINTS_FILE:?set MANIFEST_TRUST_FINGERPRINTS_FILE to an independent sha256sum file}"
    [[ -r "$MANIFEST_TRUST_FINGERPRINTS_FILE" ]] || { echo "manifest trust fingerprints are not readable: $MANIFEST_TRUST_FINGERPRINTS_FILE" >&2; exit 2; }
    trust_fingerprints="$(realpath "$MANIFEST_TRUST_FINGERPRINTS_FILE")"
    case "$trust_fingerprints" in
      "$(realpath "$target")"/*) echo "trust fingerprints must be independent of the restored snapshot" >&2; exit 2 ;;
    esac

    # sha256sum -c validates listed files but ignores unexpected extras. Require
    # the restored keyring to contain exactly the independently-approved set so a
    # tampered snapshot cannot smuggle in an untrusted signing key ID.
    if ! diff -u \
        <(awk '{name=$2; sub(/^\*/, "", name); print name}' "$trust_fingerprints" | LC_ALL=C sort -u) \
        <(find "$keyring_path" -maxdepth 1 -type f -name '*.pem' -exec basename {} \; | LC_ALL=C sort -u); then
      echo "restored manifest keyring differs from independent trust-anchor set" >&2
      exit 1
    fi
    (cd "$keyring_path" && sha256sum --strict --check "$trust_fingerprints")

    restored_manifest_count="$(find "$restored_manifest_root" -maxdepth 1 -type f -name 'manifest-*.json' -print | wc -l | tr -d ' ')"
    if [[ "$restored_manifest_count" != "$manifest_count" ]]; then
      echo "signed manifest file/DB count mismatch: files=$restored_manifest_count db=$manifest_count" >&2
      exit 1
    fi

    # A Mac snapshot can retain a different UID than the Linux runtime user.
    # Copy authenticated public inputs as the operator and run the verifier as
    # that same UID; do not relax permissions on the recovered library.
    verify_input="$(mktemp -d "$target/manifest-verify.XXXXXX")"
    mkdir "$verify_input/keyring"
    cp "$keyring_path/"*.pem "$verify_input/keyring/"
    chmod 700 "$verify_input/keyring"
    chmod 600 "$verify_input/keyring/"*.pem
    # Build once, without starting live DB dependencies. Each DB row is
    # asserted against the exact signed file.
    MANIFEST_PUBLIC_KEYRING_HOST_PATH="$verify_input/keyring" docker compose --env-file "${RESTORE_ENV_FILE:-.env}" --profile integrity build manifest-verify >/dev/null
    restore_query "SELECT manifest_version, object_key, asset_count, encode(payload_sha256,'hex'), signing_key_id, encode(signature,'hex') FROM signed_manifests ORDER BY generated_at, id" > "$target/manifest-rows.tsv"
    while IFS=$'\t' read -r version object_key db_asset_count payload_hex key_id signature_hex; do
      [[ "$object_key" == manifests/* ]] || { echo "unexpected manifest object key: $object_key" >&2; exit 1; }
      relative="${object_key#manifests/}"
      [[ -n "$relative" && "$relative" != */* && "$relative" != "." && "$relative" != ".." ]] || {
        echo "unsafe manifest object key: $object_key" >&2
        exit 1
      }
      manifest_file="$restored_manifest_root/$relative"
      [[ -f "$manifest_file" ]] || { echo "restored manifest missing for DB row: $object_key" >&2; exit 1; }
      cp "$manifest_file" "$verify_input/$relative"
      chmod 600 "$verify_input/$relative"

      # -T and </dev/null: `docker compose run` would otherwise consume the
      # loop's stdin and silently end the loop after the first manifest.
      MANIFEST_PUBLIC_KEYRING_HOST_PATH="$verify_input/keyring" docker compose --env-file "${RESTORE_ENV_FILE:-.env}" --profile integrity run --rm --no-deps -T \
        --user "$(id -u):$(id -g)" -v "$verify_input/$relative:/verify/$relative:ro" \
        manifest-verify \
        -mode verify \
        -input "/verify/$relative" \
        -object-key "$object_key" \
        -expected-version "$version" \
        -expected-asset-count "$db_asset_count" \
        -expected-payload-sha256 "$payload_hex" \
        -expected-key-id "$key_id" \
        -expected-signature-hex "$signature_hex" </dev/null
      manifests_verified=$((manifests_verified + 1))
    done < "$target/manifest-rows.tsv"
  fi

  # Never report PASS for a partial check.
  if [[ $((checked + omitted)) != "$asset_count" ]]; then
    echo "original inventory count does not match the database" >&2
    exit 1
  fi
  if [[ "$manifests_verified" != "$manifest_count" ]]; then
    echo "verified $manifests_verified of $manifest_count signed manifests" >&2
    exit 1
  fi

}

# Preserve historical foreign keys while excluding originals purged after the dump.
restore_finalize() {
  {
    cat <<'SQL'
BEGIN;
CREATE TEMP TABLE omitted_originals (id uuid PRIMARY KEY) ON COMMIT DROP;
\copy omitted_originals FROM STDIN
SQL
    cat "$target/omitted-ids.tsv"
    cat <<'SQL'
\.
UPDATE assets SET trashed_at=COALESCE(trashed_at,now()), deleted_at=now() WHERE id IN (SELECT id FROM omitted_originals);
UPDATE albums SET cover_asset_id=NULL WHERE cover_asset_id IN (SELECT id FROM omitted_originals);
DELETE FROM album_assets WHERE asset_id IN (SELECT id FROM omitted_originals);
UPDATE upload_sessions
SET state='expired', updated_at=now(), expires_at=now(), staging_key=NULL,
    verification_worker_id=NULL, verification_claimed_at=NULL,
    verification_lease_until=NULL, verification_claim_token=NULL,
    last_error_code='restore_missing_staging'
WHERE state IN ('created','uploading','received','verifying','verified','committing','quarantining');
DO $restore$
BEGIN
  IF EXISTS (SELECT FROM information_schema.columns
      WHERE table_schema='public' AND table_name='assets' AND column_name='volume') THEN
    UPDATE assets SET volume='main' WHERE volume<>'main';
  END IF;
  -- Backups hold no previews, so the gateway must draw them again.
  IF EXISTS (SELECT FROM information_schema.columns
      WHERE table_schema='public' AND table_name='assets' AND column_name='metadata_version') THEN
    UPDATE assets SET metadata_version=0 WHERE deleted_at IS NULL AND metadata_version>0;
  END IF;
  IF to_regclass('public.storage_volumes') IS NOT NULL THEN
    UPDATE storage_volumes SET state=CASE WHEN name='main' THEN 'active' ELSE 'removed' END;
  END IF;
  IF to_regclass('public.backup_destinations') IS NOT NULL THEN
    UPDATE backup_destinations SET enabled=false,ready=false,problem='',next_run_at=NULL;
    UPDATE backup_jobs SET state='failed',finished_at=now(),error_code='interrupted',
      error_detail='The database was restored.' WHERE state IN ('queued','running');
    UPDATE backup_worker_status SET seen_at=NULL;
    DELETE FROM backup_locations;
  END IF;
END
$restore$;
COMMIT;
SQL
  } | restore_sql
  asset_count="$(restore_query "SELECT count(*) FROM assets WHERE deleted_at IS NULL")"
  [[ "$asset_count" == "$checked" ]] || {
    echo 'The restored live asset count differs from the verified originals.' >&2; return 1;
  }
}
