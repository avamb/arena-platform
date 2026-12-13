# syntax=docker/dockerfile:1.7
# ============================================================
# arena_new — production multi-stage Dockerfile
# ============================================================
# Stage 1: build all Go binaries with CGO disabled so the resulting
# images are fully static and can run on distroless.
# Stage 2: gcr.io/distroless/static-debian12 — no shell, no curl,
# minimal attack surface. Health-checking is performed by the
# arena-healthcheck binary (also built in stage 1) which does a
# single GET /healthz and exits 0 or 1. This satisfies the
# Dockerfile HEALTHCHECK requirement without needing a shell.
# ============================================================

# ---- Stage 1: build ----
FROM golang:1.26.12-alpine AS build

ENV CGO_ENABLED=0 \
    GOOS=linux \
    GOFLAGS="-trimpath"

WORKDIR /src

# Cache module downloads in a dedicated layer.
COPY go.mod go.sum* ./

# Copy .env.example so documentation tests can verify env var defaults.
COPY .env.example ./

# Copy the rest of the source tree.
COPY apps ./apps

# Download and verify modules against go.sum (reproducible — no network
# access is required at compile time; -mod=readonly enforces that no changes
# to go.mod/go.sum can occur during the build).
RUN go mod download && go mod verify

# Build all the binaries with -mod=readonly to guarantee reproducibility.
RUN go build -mod=readonly -ldflags="-s -w" -o /out/arena-api         ./apps/backend/cmd/arena-api         \
 && go build -mod=readonly -ldflags="-s -w" -o /out/arena-worker      ./apps/backend/cmd/arena-worker      \
 && go build -mod=readonly -ldflags="-s -w" -o /out/arena-migrate     ./apps/backend/cmd/arena-migrate     \
 && go build -mod=readonly -ldflags="-s -w" -o /out/arena-healthcheck ./apps/backend/cmd/arena-healthcheck \
 && go build -mod=readonly -ldflags="-s -w" -o /out/arena-bot         ./apps/backend/cmd/arena-bot          && go build -mod=readonly -ldflags="-s -w" -o /out/arena-shop-import ./apps/backend/cmd/arena-shop-import \
 && go build -mod=readonly -ldflags="-s -w" -o /out/arena-slug-backfill ./apps/backend/cmd/arena-slug-backfill

# ---- Stage 2: runtime ----
FROM gcr.io/distroless/static-debian12:nonroot

WORKDIR /app

COPY --from=build /out/arena-api          /app/arena-api
COPY --from=build /out/arena-worker       /app/arena-worker
COPY --from=build /out/arena-migrate      /app/arena-migrate
COPY --from=build /out/arena-healthcheck  /app/arena-healthcheck
COPY --from=build /out/arena-bot          /app/arena-bot
# One-shot operator tool (docs/ops/shop_import.md). The runtime image has no
# shell, so the tool must be inside it: run it with
# `docker run --entrypoint /app/arena-shop-import ...`.
COPY --from=build /out/arena-shop-import  /app/arena-shop-import
# One-shot operator tool (docs/ops/event_slug_backfill.md).
COPY --from=build /out/arena-slug-backfill /app/arena-slug-backfill

USER nonroot:nonroot
EXPOSE 8080

# HEALTHCHECK uses the arena-healthcheck binary (statically linked Go) which
# performs GET /healthz and exits 0 on HTTP 200. distroless has no shell or
# curl so the dedicated binary is the idiomatic solution for this base image.
#   --interval=30s  — check every 30 s in steady state
#   --timeout=5s    — fail the check if the server does not respond in 5 s
#   --start-period=10s — give the server 10 s to boot before counting failures
#   --retries=3     — mark UNHEALTHY only after 3 consecutive failures
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/app/arena-healthcheck"]

ENTRYPOINT ["/app/arena-api"]
