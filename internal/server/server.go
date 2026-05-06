package server

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/go-chi/httprate"
	"go.uber.org/zap"
	"time"
	"strings"

	"github.com/your-org/gcp-go-platform/internal/config"
	"github.com/your-org/gcp-go-platform/internal/database"
	"github.com/your-org/gcp-go-platform/internal/handlers"
	"github.com/your-org/gcp-go-platform/internal/middleware"
	"github.com/your-org/gcp-go-platform/internal/observability"
	"github.com/your-org/gcp-go-platform/internal/services/bigquery"
	"github.com/your-org/gcp-go-platform/internal/services/firestore"
	"github.com/your-org/gcp-go-platform/internal/services/kms"
	"github.com/your-org/gcp-go-platform/internal/services/pubsub"
	gcpredis "github.com/your-org/gcp-go-platform/internal/services/redis"
	"github.com/your-org/gcp-go-platform/internal/services/storage"
	"github.com/your-org/gcp-go-platform/internal/services/tasks"
	"github.com/your-org/gcp-go-platform/internal/services/translation"
	"github.com/your-org/gcp-go-platform/internal/services/vision"
)

// Dependencies holds all service dependencies for the HTTP server.
type Dependencies struct {
	Config      *config.Config
	Logger      *zap.Logger
	DB          *database.DB
	Firestore   *firestore.Service
	Redis       *gcpredis.Service
	Storage     *storage.Service
	PubSub      *pubsub.Service
	Tasks       *tasks.Service
	BigQuery    *bigquery.Service
	Vision      *vision.Service
	Translation *translation.Service
	KMS         *kms.Service
	Metrics     *observability.Metrics
}

// New builds the chi router with all middleware and routes.
func New(deps *Dependencies) http.Handler {
	r := chi.NewRouter()

	// ── Global middleware ──────────────────────────────────────────────────────
	r.Use(chimiddleware.RealIP)
	r.Use(chimiddleware.RequestID)
	r.Use(chimiddleware.Recoverer)
	r.Use(chimiddleware.CleanPath)
	r.Use(chimiddleware.Compress(5))

	// Structured request logging → Cloud Logging
	r.Use(middleware.RequestLogger(deps.Logger, deps.Config, deps.Metrics))

	// Security headers
	r.Use(middleware.SecurityHeaders)

	// CORS
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   strings.Split(deps.Config.Env, ","),
		AllowedMethods:   []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type", "X-Request-ID"},
		ExposedHeaders:   []string{"X-Request-ID"},
		AllowCredentials: true,
		MaxAge:           300,
	}))

	// Global rate limit: 500 req/15min per IP
	r.Use(httprate.LimitByIP(500, 15*time.Minute))

	// ── Health & readiness ────────────────────────────────────────────────────
	healthHandler := handlers.NewHealthHandler(deps.DB, deps.Redis, deps.Firestore, deps.Logger)
	r.Get("/health", healthHandler.Full)
	r.Get("/health/live", healthHandler.Live)
	r.Get("/health/ready", healthHandler.Ready)

	// ── API v1 ────────────────────────────────────────────────────────────────
	r.Route("/api/v1", func(r chi.Router) {
		// Authenticated routes — Firebase JWT verification
		r.Group(func(r chi.Router) {
			r.Use(middleware.FirebaseAuth(deps.Config, deps.Redis, deps.DB, deps.Logger))

			// Stricter rate limit for mutating endpoints: 60 req/min
			r.Use(httprate.LimitByIP(60, time.Minute))

			// Content
			contentHandler := handlers.NewContentHandler(
				deps.DB, deps.Firestore, deps.Redis, deps.PubSub,
				deps.Tasks, deps.BigQuery, deps.KMS, deps.Metrics, deps.Logger,
			)
			r.Route("/content", func(r chi.Router) {
				r.Get("/", contentHandler.List)
				r.Post("/", contentHandler.Create)
				r.Get("/{id}", contentHandler.Get)
				r.Patch("/{id}", contentHandler.Update)
				r.Delete("/{id}", contentHandler.Delete)
				r.Put("/{id}/draft", contentHandler.SaveDraft)
				r.Get("/{id}/draft", contentHandler.GetDraft)
			})

			// Media
			mediaHandler := handlers.NewMediaHandler(
				deps.DB, deps.Storage, deps.Vision, deps.Tasks,
				deps.Firestore, deps.Config, deps.Metrics, deps.Logger,
			)
			r.Route("/media", func(r chi.Router) {
				r.Get("/", mediaHandler.List)
				r.Post("/upload", mediaHandler.Upload)
				r.Post("/upload-url", mediaHandler.GetUploadURL)
				r.Get("/{id}/url", mediaHandler.GetDownloadURL)
				r.Delete("/{id}", mediaHandler.Delete)
			})

			// Analytics
			analyticsHandler := handlers.NewAnalyticsHandler(
				deps.BigQuery, deps.Redis, deps.Config, deps.Logger,
			)
			r.Route("/analytics", func(r chi.Router) {
				r.Post("/events", analyticsHandler.Track)
				r.Get("/content/{contentId}/metrics", analyticsHandler.ContentMetrics)
				r.Get("/dashboard", analyticsHandler.Dashboard) // admin only
			})

			// Translation
			translateHandler := handlers.NewTranslateHandler(
				deps.Translation, deps.Redis, deps.DB, deps.Logger,
			)
			r.Route("/translate", func(r chi.Router) {
				r.Post("/text", translateHandler.Text)
				r.Post("/batch", translateHandler.Batch)
				r.Post("/detect", translateHandler.DetectLanguage)
				r.Get("/languages", translateHandler.Languages)
				r.Post("/content/{id}", translateHandler.TranslateContent)
			})
		})
	})

	// ── Internal endpoints (Cloud Tasks / Scheduler / Pub/Sub push) ──────────
	internalHandler := handlers.NewInternalHandler(
		deps.DB, deps.Vision, deps.Storage, deps.Config, deps.Logger,
	)
	r.Route("/internal", func(r chi.Router) {
		r.Use(middleware.InternalAuth(deps.Config))
		r.Post("/tasks", internalHandler.TaskWorker)
		r.Post("/scheduler/{job}", internalHandler.SchedulerJob)
		r.Post("/pubsub/{topic}", internalHandler.PubSubPush)
	})

	deps.Logger.Info("✅ HTTP router configured")
	return r
}
