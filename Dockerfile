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
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/backup-worker ./cmd/backup-worker \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/media-recover ./cmd/media-recover

# restic's own release is built with a Go that has known flaws, so it is built
# here from its source, which Go checks against the public checksum database.
FROM ${GO_BUILD_IMAGE} AS restic
WORKDIR /restic
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go mod download github.com/restic/restic@v0.20.0 \
    && cp -R /go/pkg/mod/github.com/restic/restic@v0.20.0/. . \
    && chmod -R u+w . \
    && go get golang.org/x/net@v0.64.0 \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=0.20.0" -o /out/restic ./cmd/restic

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
RUN apk add --no-cache rclone=1.72.1-r4 postgresql18-client=18.7-r0 tzdata=2026f-r0
COPY --from=restic /out/restic /usr/local/bin/restic
COPY --from=build /out/backup-worker /usr/local/bin/backup-worker
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/backup-worker"]

FROM runtime-base AS media-recover
COPY --from=build /out/media-recover /usr/local/bin/media-recover
ENTRYPOINT ["/usr/local/bin/media-recover"]

# Keep the Internet-facing gateway as Docker's default final target. CI still
# builds and scans every privileged/offline tool target explicitly.
FROM gateway AS release
