SHELL := /usr/bin/env bash
.DEFAULT_GOAL := help
# Shown in the admin panel.
export APP_VERSION := $(shell git describe --always --dirty 2>/dev/null)
ALL_PROFILES := --profile gateway --profile edge --profile protocol-lab --profile integrity --profile observability --profile audit --profile maintenance

.PHONY: help
help: ## Show available commands
	@grep -E '^[a-zA-Z0-9_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-22s\033[0m %s\n",$$1,$$2}'

.PHONY: env
env: ## Create .env from the safe example when absent
	@test -f .env || cp .env.example .env

.PHONY: secrets
secrets: env ## Generate missing/placeholder secrets in .env (never prints or rotates them)
	bash scripts/generate-secrets.sh

.PHONY: config
config: env ## Validate the Compose model without starting containers
	docker compose $(ALL_PROFILES) config --quiet

.PHONY: resolve-image-digests
resolve-image-digests: ## Resolve external Compose tags to immutable digest refs
	bash scripts/resolve-image-digests.sh

.PHONY: verify-image-digests
verify-image-digests: ## Fail unless external Compose images are pinned by sha256 digest
	bash scripts/verify-image-digests.sh

.PHONY: db-up
db-up: env ## Start PostgreSQL for local development
	docker compose up -d --wait postgres

.PHONY: protocol-lab-up
protocol-lab-up: env ## Start the loopback-only tus protocol lab
	docker compose --profile protocol-lab up -d --wait postgres tusd-lab

.PHONY: gateway-up
gateway-up: secrets ## Start the authenticated gateway on loopback (requires token key)
	docker compose --profile gateway up -d --build --wait postgres upload-gateway backup-worker

.PHONY: edge-up
edge-up: secrets ## Start gateway plus Cloudflare Tunnel after configuring its token
	@test -n "$$(sed -n 's/^CLOUDFLARE_TUNNEL_TOKEN=//p' .env)" || (echo "set CLOUDFLARE_TUNNEL_TOKEN in .env"; exit 1)
	docker compose --profile gateway --profile edge up -d --build --wait postgres upload-gateway backup-worker cloudflared

.PHONY: tailnet-up
tailnet-up: secrets ## Start gateway plus private Tailscale ingress (https://<host>.<tailnet>.ts.net)
	@test -n "$$(sed -n 's/^TAILSCALE_AUTHKEY=//p' .env)" -o -s .data/tailscale/tailscaled.state || (echo "set TAILSCALE_AUTHKEY in .env (first start only)"; exit 1)
	mkdir -p .data/tailscale
	docker compose --profile gateway --profile tailnet up -d --build --wait postgres upload-gateway backup-worker tailscale
	@host="$$(docker compose --profile tailnet exec -T tailscale tailscale --socket=/tmp/tailscaled.sock status --json 2>/dev/null \
		| sed -n 's/.*"DNSName": *"\([^"]*\)\.".*/\1/p' | head -n1)"; \
	if [ -n "$$host" ] && [ "$$(sed -n 's/^CANONICAL_HOST=//p' .env)" != "$$host" ]; then \
		if grep -q '^CANONICAL_HOST=' .env; then sed -i.bak "s#^CANONICAL_HOST=.*#CANONICAL_HOST=$$host#" .env && rm -f .env.bak; \
		else printf 'CANONICAL_HOST=%s\n' "$$host" >> .env; fi; \
		docker compose --profile gateway up -d --wait upload-gateway >/dev/null; \
	fi; \
	echo "Family web app: https://$$host/app/"

.PHONY: observability-up
observability-up: env ## Start private metrics, Prometheus, Alertmanager, and Grafana
	mkdir -p .data/alertmanager/data .data/backup-status
	docker compose --profile observability up -d --build --wait postgres metrics-exporter prometheus alertmanager grafana

.PHONY: alert-email
alert-email: env ## Render+validate Alertmanager email config from ALERT_* in .env (prompts for SMTP password)
	bash scripts/configure-alert-email.sh $(if $(RESET_PASSWORD),--reset-password,)

.PHONY: alert-test
alert-test: ## Send a synthetic alert through Alertmanager (firing now, resolved ~5 min later)
	docker compose --profile observability exec -T alertmanager amtool alert add PhotoCloudTestAlert \
		'severity="info"' --annotation='summary="Test alert from make alert-test; no action needed"' \
		--alertmanager.url=http://127.0.0.1:9093
	@echo "Sent. Expect a FIRING email within ~1 minute and a RESOLVED email after ~5 minutes."

.PHONY: create-user
create-user: ## Create an invite-only family user in the running stack
	@test -n "$(EMAIL)" || (echo "usage: make create-user EMAIL=name@example.com [ROLE=member]"; exit 1)
	docker compose --profile admin run --build --rm admin create-user -email "$(EMAIL)" -role "$(or $(ROLE),member)"

.PHONY: set-role
set-role: ## Choose who may open the admin panel: EMAIL=name@example.com ROLE=admin|member
	@test -n "$(EMAIL)" -a -n "$(ROLE)" || (echo "usage: make set-role EMAIL=name@example.com ROLE=admin|member"; exit 1)
	docker compose --profile admin run --build --rm admin set-role -email "$(EMAIL)" -role "$(ROLE)"

.PHONY: list-users
list-users: ## List accounts with state, MFA and active device count
	docker compose --profile admin run --build --rm admin list-users

ACCOUNT_ACTIONS := disable-user enable-user reset-password revoke-sessions reset-mfa
.PHONY: account-actions $(ACCOUNT_ACTIONS)
account-actions: ## make disable-user|enable-user|reset-password|revoke-sessions|reset-mfa EMAIL=...
	@echo "usage: make <$(ACCOUNT_ACTIONS)> EMAIL=name@example.com (see docs/runbooks/account-lifecycle.md)"

$(ACCOUNT_ACTIONS):
	@test -n "$(EMAIL)" || (echo "usage: make $@ EMAIL=name@example.com"; exit 1)
	docker compose --profile admin run --build --rm admin $@ -email "$(EMAIL)"

.PHONY: delete-user
delete-user: ## Start account deletion (see docs/runbooks/account-lifecycle.md)
	@test -n "$(EMAIL)" || (echo "usage: make delete-user EMAIL=name@example.com CONFIRM=name@example.com"; exit 1)
	docker compose --profile admin run --build --rm admin delete-user -email "$(EMAIL)" -confirm "$(CONFIRM)"

.PHONY: scrub
scrub: env ## Re-read and SHA-256 every committed original
	docker compose --profile integrity run --build --rm scrub $(SCRUB_ARGS)

.PHONY: integrity-cycle
integrity-cycle: env ## Full-byte scrub followed by a new signed manifest
	bash scripts/integrity-cycle.sh

.PHONY: manifest-verify
manifest-verify: env ## Verify one signed manifest with the public trust key
	@test -n "$(MANIFEST_FILE)" || (echo "usage: make manifest-verify MANIFEST_FILE=manifest-...json [MANIFEST_ARGS=...]"; exit 1)
	docker compose --profile integrity run --build --rm manifest-verify -mode verify -input "/manifests/$(notdir $(MANIFEST_FILE))" -object-key "manifests/$(notdir $(MANIFEST_FILE))" $(MANIFEST_ARGS)

.PHONY: manifest-reconcile
manifest-reconcile: env ## Repair a verified manifest file -> DB linkage crash window
	@test -n "$(MANIFEST_FILE)" -a -n "$(OBJECT_KEY)" || (echo "usage: make manifest-reconcile MANIFEST_FILE=manifest-...json OBJECT_KEY=manifests/manifest-...json"; exit 1)
	docker compose --profile integrity run --build --rm manifest-verify -mode reconcile -input "/manifests/$(notdir $(MANIFEST_FILE))" -object-key "$(OBJECT_KEY)"

.PHONY: session-maintenance
session-maintenance: env ## Prune expired/revoked refresh generations past retention
	docker compose --profile maintenance run --build --rm session-maintenance

.PHONY: audit-export
audit-export: env ## Export append-only upload events to JSONL + SHA-256
	bash scripts/export-audit.sh

.PHONY: connect-google-drive
connect-google-drive: ## Connect Google Drive with host rclone (HEADLESS=1 for remote authorization)
	bash scripts/connect-google-drive.sh $(if $(filter 1,$(HEADLESS)),--headless,)

.PHONY: media-recover
media-recover: ## Decrypt originals offline with the media key
	go run ./cmd/media-recover -media-root "$(MEDIA_ROOT)" -key "$(MEDIA_KEY_HOST_PATH)" -output "$(OUTPUT)"

.PHONY: show-backup-key
show-backup-key: ## Display the restic password for offline safekeeping
	@source scripts/lib/load-env.sh; load_dotenv .env BACKUP_PASSWORD_HOST_PATH; \
	  key="$${BACKUP_PASSWORD_HOST_PATH:-./.data/secrets/restic-password}"; \
	  test -s "$$key" && echo "Keep a copy of this key elsewhere; every backup requires it." && cat "$$key"

.PHONY: recovery-kit
recovery-kit: ## Create or refresh the encrypted recovery kit (ARGS="--quiet" skips confirmation)
	bash scripts/recovery-kit.sh create $(ARGS)

.PHONY: recovery-kit-open
recovery-kit-open: ## Open and verify a recovery kit using the recovery code file
	@test -n "$(KIT)" -a -n "$(CODE_FILE)" -a -n "$(OUTPUT)" || (echo "usage: make recovery-kit-open KIT=/path/to/recovery-kit.enc CODE_FILE=/path/to/code OUTPUT=/path/to/empty-directory"; exit 1)
	bash scripts/recovery-kit.sh open "$(KIT)" "$(CODE_FILE)" "$(OUTPUT)"

.PHONY: restore-drill
restore-drill: env ## Restore a snapshot into isolation and re-hash all originals
	bash scripts/restore-drill.sh $(RESTORE_ARGS)

.PHONY: restore-live
restore-live: env ## Restore a snapshot into an empty stack and verify before serving
	bash scripts/restore-live.sh

.PHONY: synthetic-probe
synthetic-probe: ## Exercise login -> resumable upload -> verify -> download SHA-256
	@test -n "$(BASE_URL)" -a -n "$(EMAIL)" -a -n "$(PASSWORD_FILE)" || (echo "usage: make synthetic-probe BASE_URL=https://... EMAIL=probe@example.com PASSWORD_FILE=/path/to/password [PROBE_ARGS=...]"; exit 1)
	go run ./cmd/synthetic-probe -base-url "$(BASE_URL)" -email "$(EMAIL)" -password-file "$(PASSWORD_FILE)" $(PROBE_ARGS)

.PHONY: synthetic-probe-docker
synthetic-probe-docker: env ## Run the synthetic probe inside the private Docker ingress network
	@test -n "$(EMAIL)" -a -n "$(PASSWORD_FILE)" || (echo "usage: make synthetic-probe-docker EMAIL=probe@example.com PASSWORD_FILE=/absolute/path/to/password [PROBE_ARGS=...]"; exit 1)
	@test -f "$(PASSWORD_FILE)" || (echo "probe password file not found: $(PASSWORD_FILE)"; exit 1)
	docker compose --profile gateway run --build --rm \
		-v "$(abspath $(PASSWORD_FILE)):/run/secrets/probe-password:ro" \
		synthetic-probe \
		-base-url http://upload-gateway:8080 \
		-allow-http-host upload-gateway \
		-email "$(EMAIL)" \
		-password-file /run/secrets/probe-password \
		$(PROBE_ARGS)

.PHONY: chaos-resume
chaos-resume: env ## Restart the local gateway during a slow resumable upload
	bash scripts/chaos-resume.sh

.PHONY: install-systemd
install-systemd: ## Install integrity and maintenance timers on a Linux host
	@test "$$(id -u)" -eq 0 || (echo "run with sudo: sudo make install-systemd"; exit 1)
	install -m 0644 deploy/systemd/family-photo-cloud-integrity.service /etc/systemd/system/
	install -m 0644 deploy/systemd/family-photo-cloud-integrity.timer /etc/systemd/system/
	install -m 0644 deploy/systemd/family-photo-cloud-session-maintenance.service /etc/systemd/system/
	install -m 0644 deploy/systemd/family-photo-cloud-session-maintenance.timer /etc/systemd/system/
	systemctl daemon-reload
	@echo "Review unit paths/environment, then enable explicitly: systemctl enable --now family-photo-cloud-{integrity,session-maintenance}.timer"

.PHONY: status
status: ## Show local container state across all profiles
	docker compose $(ALL_PROFILES) ps --all

.PHONY: logs
logs: ## Tail local service logs across all profiles
	docker compose $(ALL_PROFILES) logs -f --tail=100

.PHONY: down
down: ## Stop local services without deleting data
	docker compose $(ALL_PROFILES) down --remove-orphans

.PHONY: test
test: config ## Run Go tests, vet, formatting, shell, and repository contract checks
	@test -z "$$(gofmt -l cmd internal)" || (echo "gofmt required:"; gofmt -l cmd internal; exit 1)
	find scripts -type f -name '*.sh' -print0 | xargs -0 -n1 bash -n
	GOMODCACHE=$(CURDIR)/.cache/go-mod GOPATH=$(CURDIR)/.cache/go go test ./...
	GOMODCACHE=$(CURDIR)/.cache/go-mod GOPATH=$(CURDIR)/.cache/go go vet ./...
	@for sql in db/migrations/*.sql; do test -s "$$sql" || exit 1; done
	@echo "repository checks passed"

.PHONY: ios-parse
ios-parse: ## Parse the iOS/Share Extension scaffold without full Xcode
	swiftc -parse $$(rg --files ios -g '*.swift')
	ruby -e 'require "yaml"; YAML.load_file("ios/project.yml")'

.PHONY: host-preflight
host-preflight: ## Check Linux media, drive mounts and service write access
	bash scripts/host-preflight.sh $(PREFLIGHT_ARGS)

.PHONY: add-drive drives-status
add-drive: ## Add or remove an optional photo or backup drive (Linux, sudo)
	bash scripts/add-drive.sh $(DRIVE_ARGS)

drives-status: ## Show on-disk release status for configured photo drives (Linux, sudo)
	bash scripts/add-drive.sh --status

.PHONY: ios-test
ios-test: ## Generate the iOS project and run simulator XCTest (requires full Xcode + XcodeGen)
	bash scripts/ios-test.sh

.PHONY: integration-test
integration-test: ## Run PostgreSQL 18 upload + account/MFA integration tests without Docker
	GOMODCACHE=$(CURDIR)/.cache/go-mod GOPATH=$(CURDIR)/.cache/go GOCACHE=$(CURDIR)/.cache/go-build go test -tags=integration -count=1 ./internal/upload ./internal/account ./internal/library
