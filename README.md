# GCP Go Platform

A **production-grade Go REST API** integrating **20+ Google Cloud Platform services**. Deployed on Cloud Run with a `scratch`-based Docker image (~10MB), zero runtime dependencies, and full observability.

## 📦 Tech Stack

- **Language**: Go 1.22
- **Router**: `chi` (lightweight, idiomatic)
- **Database client**: `pgx/v5` connection pool
- **Logging**: `zap` → Cloud Logging
- **Tracing**: OpenCensus → Stackdriver Cloud Trace
- **Cache**: `go-redis/v9` → Memorystore

## ☁️ GCP Services (20+)

| Service | Package | Purpose |
|---|---|---|
| **Cloud Run** | - | Serverless container, auto-scaling, graceful shutdown |
| **Cloud SQL (PostgreSQL 16)** | `cloudsqlconn` | Primary DB with IAM auth, Cloud SQL Auth Connector |
| **Firestore** | `cloud.google.com/go/firestore` | Activity feed, autosave drafts, distributed counters |
| **Memorystore (Redis)** | `go-redis/v9` | Cache-aside, distributed locks, rate limiting |
| **Cloud Storage** | `cloud.google.com/go/storage` | Uploads, v4 signed URLs, client-side direct upload |
| **Pub/Sub** | `cloud.google.com/go/pubsub` | Content events, dead-letter, retry policies |
| **Cloud Tasks** | `cloud.google.com/go/cloudtasks` | Async jobs with OIDC auth, exponential backoff |
| **Cloud Scheduler** | push endpoint | Cron jobs → /internal/scheduler |
| **BigQuery** | `cloud.google.com/go/bigquery` | Analytics streaming inserts, SQL queries |
| **Cloud Vision API** | `cloud.google.com/go/vision/v2` | SafeSearch, labels, OCR from GCS URI |
| **Cloud Translation API** | `cloud.google.com/go/translate` | NMT translate, batch, language detection |
| **Cloud KMS** | `cloud.google.com/go/kms` | Envelope encryption (AES-256-GCM + KMS key wrapping) |
| **Secret Manager** | `cloud.google.com/go/secretmanager` | Runtime secrets with in-memory cache |
| **Firebase Auth** | `firebase.google.com/go/v4` | JWT verification, custom claims (RBAC) |
| **Cloud Logging** | `cloud.google.com/go/logging` | Structured JSON via zap, trace correlation |
| **Cloud Monitoring** | `cloud.google.com/go/monitoring` | Custom metrics (latency, throughput, errors) |
| **Cloud Trace** | `contrib.go.opencensus.io/exporter/stackdriver` | Distributed tracing (10% sampling in prod) |
| **Cloud Profiler** | `cloud.google.com/go/profiler` | Continuous CPU + heap profiling |
| **Error Reporting** | auto (from Cloud Logging) | Error aggregation and alerting |
| **Artifact Registry** | cloudbuild.yaml | Container image storage |
| **Cloud Build** | `cloudbuild.yaml` | CI/CD: vet → test → build → scan → deploy |

## 📁 Project Structure

```
gcp-go-app/
├── cmd/server/main.go           # Entry point — bootstrap all services
├── internal/
│   ├── config/config.go         # Config loader (env + Secret Manager)
│   ├── server/server.go         # chi router + middleware chain
│   ├── middleware/middleware.go  # Firebase auth, logging, RBAC, security headers
│   ├── handlers/handlers.go     # All HTTP handlers (content, media, analytics, etc.)
│   ├── models/models.go         # Domain models
│   ├── database/postgres.go     # Cloud SQL Auth Connector pool + migrations
│   ├── observability/           # Logging, Trace, Profiler, Monitoring
│   └── services/
│       ├── secretmanager/       # Secret Manager with TTL cache
│       ├── firestore/           # Activity feed, drafts, counters
│       ├── redis/               # Cache-aside, locks, rate limiting
│       ├── storage/             # Upload, signed URLs
│       ├── pubsub/              # Publish, subscribe, dead-letter
│       ├── tasks/               # Cloud Tasks enqueue
│       ├── bigquery/            # Streaming inserts, analytics queries
│       ├── vision/              # Image analysis, SafeSearch
│       ├── translation/         # Translate, detect, batch
│       └── kms/                 # Envelope encryption
├── pkg/apperrors/               # Typed error types
├── go.mod / go.sum
├── Dockerfile                   # 2-stage build → scratch image (~10MB)
├── cloudbuild.yaml              # CI/CD pipeline
├── .env.example
├── .gitignore
└── scripts/setup-gcp.sh        # Provision all GCP resources
```

## 🚀 Quick Start

### Prerequisites
- Go 1.22+
- Docker
- `gcloud` CLI authenticated
- Local PostgreSQL + Redis (or Cloud SQL Auth Proxy + Memorystore)

### 1. Provision infrastructure
```bash
chmod +x scripts/setup-gcp.sh
GCP_PROJECT_ID=my-project ./scripts/setup-gcp.sh
```

### 2. Local development
```bash
cp .env.example .env
# Edit .env with your values

# Start Cloud SQL Auth Proxy (terminal 1)
cloud-sql-proxy my-project:us-central1:go-platform-db

# Start local Redis (terminal 2)
redis-server

# Run the server (terminal 3)
go run ./cmd/server
```

### 3. Build & test
```bash
go build ./...
go test -race ./...
go vet ./...
```

### 4. Build Docker image
```bash
docker build -t gcp-go-platform .
docker run -p 8080:8080 --env-file .env gcp-go-platform
```

### 5. Deploy to Cloud Run
```bash
gcloud builds submit --config=cloudbuild.yaml .
```

## 🔐 Security Highlights

- **Scratch Docker image** — no shell, no package manager, minimal attack surface
- **Non-root UID 65532** — even inside a scratch container
- **IAM auth** — Cloud SQL connector uses Workload Identity (no passwords in prod)
- **Envelope encryption** — PII data uses AES-256-GCM + KMS key wrapping
- **Firebase JWT** — verified per request; cached 5 min in Redis
- **RBAC** — custom Firebase claims; `RequireRole("admin")` middleware
- **Security headers** — HSTS, CSP, X-Frame-Options, etc.
- **Static binary** — `CGO_ENABLED=0`, `-trimpath`, no file paths in binary

## 📊 Observability

```
HTTP Request
  → zap structured log → Cloud Logging
  → OpenCensus span → Cloud Trace
  → Custom metric → Cloud Monitoring (latency, throughput, error rate)

Process
  → Cloud Profiler (continuous CPU + heap)
  → Cloud Error Reporting (uncaught errors)
  → Health probes: /health /health/live /health/ready
```

## API Endpoints

```
GET  /health               Full dependency health check
GET  /health/live          Liveness probe (Cloud Run)
GET  /health/ready         Readiness probe (Cloud Run)

POST /api/v1/content               Create content
GET  /api/v1/content               List content
GET  /api/v1/content/:id           Get content
PATCH /api/v1/content/:id          Update content
DELETE /api/v1/content/:id         Delete content
PUT  /api/v1/content/:id/draft     Autosave draft (Firestore)
GET  /api/v1/content/:id/draft     Get draft

POST /api/v1/media/upload          Upload + Vision analysis
POST /api/v1/media/upload-url      Get direct GCS upload URL
GET  /api/v1/media/:id/url         Get signed download URL
GET  /api/v1/media                 List media
DELETE /api/v1/media/:id           Delete media

POST /api/v1/analytics/events                  Track event (BigQuery)
GET  /api/v1/analytics/content/:id/metrics     Content metrics
GET  /api/v1/analytics/dashboard               Dashboard (admin)

POST /api/v1/translate/text              Translate text
POST /api/v1/translate/batch             Batch translate
POST /api/v1/translate/detect            Detect language
GET  /api/v1/translate/languages         Supported languages
POST /api/v1/translate/content/:id       Translate content

POST /internal/tasks               Cloud Tasks worker
POST /internal/scheduler/:job      Cloud Scheduler handler
POST /internal/pubsub/:topic       Pub/Sub push handler
```
