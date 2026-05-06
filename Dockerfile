# ── Stage 1: Build ────────────────────────────────────────────────────────────
FROM golang:1.22-alpine AS builder

# Install CA certs and git (needed for private modules)
RUN apk add --no-cache ca-certificates git tzdata

WORKDIR /app

# Cache dependencies first
COPY go.mod go.sum ./
RUN go mod download && go mod verify

# Copy source and build
COPY . .

# Build with optimisations:
#   -trimpath   : removes file system paths from binary (security)
#   -ldflags    : strips debug info, sets build metadata
#   CGO_ENABLED=0 : fully static binary (no libc dependency)
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
    -trimpath \
    -ldflags="-w -s -X main.version=$(git describe --tags --always --dirty 2>/dev/null || echo 'dev')" \
    -o /bin/server \
    ./cmd/server

# ── Stage 2: Minimal Runtime ──────────────────────────────────────────────────
FROM scratch

# Copy CA certs for HTTPS/TLS calls to GCP APIs
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
# Copy timezone data
COPY --from=builder /usr/share/zoneinfo /usr/share/zoneinfo
# Copy the compiled binary
COPY --from=builder /bin/server /server

# Cloud Run injects PORT (default 8080)
ENV PORT=8080
ENV TZ=UTC

# Non-root user — scratch images don't have useradd, so we use numeric UID
USER 65532:65532

EXPOSE 8080

# Entrypoint — no shell needed in scratch
ENTRYPOINT ["/server"]

# ── Health check ──────────────────────────────────────────────────────────────
# Cloud Run uses its own HTTP health probes, but this covers local Docker runs
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/server", "-healthcheck"] || exit 1
