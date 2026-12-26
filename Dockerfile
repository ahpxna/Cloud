# syntax=docker/dockerfile:1.7
ARG GO_BUILD_IMAGE=golang:1.26.12-alpine3.24
ARG RUNTIME_IMAGE=alpine:3.23
FROM ${GO_BUILD_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG APP_VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=$APP_VERSION" -o /out/upload-gateway ./cmd/upload-gateway \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/admin ./cmd/admin \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/manifest ./cmd/manifest \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/scrub ./cmd/scrub \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/metrics-exporter ./cmd/metrics-exporter \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/synthetic-probe ./cmd/synthetic-probe \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/audit-export ./cmd/audit-export \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/migrate ./cmd/migrate \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/session-maintenance ./cmd/session-maintenance \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/backup-worker ./cmd/backup-worker

FROM ${RUNTIME_IMAGE} AS runtime-base
# Pull security-fixed packages from the selected Alpine release before adding
# runtime dependencies. Security CI scans every final target built from this
# shared stage, so a single patched runtime base protects all service images.
RUN apk upgrade --no-cache \
    && apk add --no-cache ca-certificates \
    && addgroup -S -g 10001 photo \
    && adduser -S -D -H -u 10001 -G photo photo
USER 10001:10001
EXPOSE 8080

FROM runtime-base AS gateway
COPY --from=build /out/upload-gateway /usr/local/bin/upload-gateway
ENTRYPOINT ["/usr/local/bin/upload-gateway"]

FROM runtime-base AS admin
COPY --from=build /out/admin /usr/local/bin/admin
ENTRYPOINT ["/usr/local/bin/admin"]

FROM runtime-base AS manifest
COPY --from=build /out/manifest /usr/local/bin/manifest
ENTRYPOINT ["/usr/local/bin/manifest"]

FROM runtime-base AS scrub
COPY --from=build /out/scrub /usr/local/bin/scrub
ENTRYPOINT ["/usr/local/bin/scrub"]

FROM runtime-base AS metrics-exporter
COPY --from=build /out/metrics-exporter /usr/local/bin/metrics-exporter
ENTRYPOINT ["/usr/local/bin/metrics-exporter"]

FROM runtime-base AS synthetic-probe
COPY --from=build /out/synthetic-probe /usr/local/bin/synthetic-probe
ENTRYPOINT ["/usr/local/bin/synthetic-probe"]

FROM runtime-base AS audit-export
COPY --from=build /out/audit-export /usr/local/bin/audit-export
ENTRYPOINT ["/usr/local/bin/audit-export"]

FROM runtime-base AS migrate
COPY --from=build /out/migrate /usr/local/bin/migrate
COPY db/migrations /app/migrations
ENTRYPOINT ["/usr/local/bin/migrate"]

FROM runtime-base AS session-maintenance
COPY --from=build /out/session-maintenance /usr/local/bin/session-maintenance
ENTRYPOINT ["/usr/local/bin/session-maintenance"]

FROM runtime-base AS backup-worker
USER root
ARG TARGETARCH
RUN apk add --no-cache rclone=1.72.1-r4 postgresql18-client=18.7-r0 tzdata=2026f-r0 \
    && case "$TARGETARCH" in \
         amd64) sha=0ccd9fa7885074a24603b051e01bf9bd8b5e45d6a1791e9d9887e9e9372107f7 ;; \
         arm64) sha=1188daded239bccb5952a01d2ad33e77a0d3dc34f9d9fc1e7fdda618d44938ef ;; \
         *) exit 1 ;; \
       esac \
    && wget -q -O /tmp/restic.bz2 "https://github.com/restic/restic/releases/download/v0.20.0/restic_0.20.0_linux_${TARGETARCH}.bz2" \
    && echo "$sha  /tmp/restic.bz2" | sha256sum -c - \
    && bunzip2 -c /tmp/restic.bz2 > /usr/local/bin/restic \
    && chmod 0755 /usr/local/bin/restic \
    && rm /tmp/restic.bz2
COPY --from=build /out/backup-worker /usr/local/bin/backup-worker
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/backup-worker"]

# Keep the Internet-facing gateway as Docker's default final target. CI still
# builds and scans every privileged/offline tool target explicitly.
FROM gateway AS release
