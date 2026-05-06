package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"go.uber.org/zap"

	"github.com/your-org/gcp-go-platform/internal/config"
	"github.com/your-org/gcp-go-platform/internal/database"
	"github.com/your-org/gcp-go-platform/internal/observability"
	"github.com/your-org/gcp-go-platform/internal/server"
	"github.com/your-org/gcp-go-platform/internal/services/bigquery"
	"github.com/your-org/gcp-go-platform/internal/services/firestore"
	"github.com/your-org/gcp-go-platform/internal/services/kms"
	"github.com/your-org/gcp-go-platform/internal/services/pubsub"
	gcpredis "github.com/your-org/gcp-go-platform/internal/services/redis"
	"github.com/your-org/gcp-go-platform/internal/services/secretmanager"
	"github.com/your-org/gcp-go-platform/internal/services/storage"
	"github.com/your-org/gcp-go-platform/internal/services/tasks"
	"github.com/your-org/gcp-go-platform/internal/services/translation"
	"github.com/your-org/gcp-go-platform/internal/services/vision"
)

func main() {
	// Load .env in development
	if os.Getenv("NODE_ENV") != "production" {
		_ = godotenv.Load()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// ── Bootstrap observability first (logging, tracing, profiling) ──────────
	logger, err := observability.NewLogger()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize logger: %v\n", err)
		os.Exit(1)
	}
	defer logger.Sync() //nolint:errcheck

	// ── Load configuration (env vars + Secret Manager) ───────────────────────
	cfg, err := config.Load(ctx, logger)
	if err != nil {
		logger.Fatal("failed to load config", zap.Error(err))
	}
	logger.Info("✅ Configuration loaded", zap.String("project", cfg.GCP.ProjectID))

	// ── Initialize Cloud Trace + Profiler ─────────────────────────────────────
	traceFlush, err := observability.InitTracing(cfg)
	if err != nil {
		logger.Warn("failed to init Cloud Trace", zap.Error(err))
	} else {
		defer traceFlush()
	}

	if err := observability.InitProfiler(cfg); err != nil {
		logger.Warn("failed to init Cloud Profiler", zap.Error(err))
	}

	// ── Initialize all GCP services ───────────────────────────────────────────
	logger.Info("🔧 Initializing GCP services...")

	smSvc, err := secretmanager.New(ctx, cfg)
	if err != nil {
		logger.Fatal("failed to init Secret Manager", zap.Error(err))
	}
	defer smSvc.Close()

	db, err := database.New(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("failed to init Cloud SQL", zap.Error(err))
	}
	defer db.Close()

	fsSvc, err := firestore.New(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("failed to init Firestore", zap.Error(err))
	}
	defer fsSvc.Close()

	redisSvc, err := gcpredis.New(cfg, logger)
	if err != nil {
		logger.Fatal("failed to init Memorystore Redis", zap.Error(err))
	}
	defer redisSvc.Close()

	storageSvc, err := storage.New(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("failed to init Cloud Storage", zap.Error(err))
	}
	defer storageSvc.Close()

	pubsubSvc, err := pubsub.New(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("failed to init Pub/Sub", zap.Error(err))
	}
	defer pubsubSvc.Close()

	tasksSvc, err := tasks.New(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("failed to init Cloud Tasks", zap.Error(err))
	}
	defer tasksSvc.Close()

	bqSvc, err := bigquery.New(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("failed to init BigQuery", zap.Error(err))
	}
	defer bqSvc.Close()

	visionSvc, err := vision.New(ctx, logger)
	if err != nil {
		logger.Fatal("failed to init Cloud Vision", zap.Error(err))
	}
	defer visionSvc.Close()

	translateSvc, err := translation.New(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("failed to init Cloud Translation", zap.Error(err))
	}
	defer translateSvc.Close()

	kmsSvc, err := kms.New(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("failed to init Cloud KMS", zap.Error(err))
	}

	metricsSvc, err := observability.NewMetrics(ctx, cfg, logger)
	if err != nil {
		logger.Warn("failed to init Cloud Monitoring metrics", zap.Error(err))
	}

	logger.Info("✅ All GCP services initialized")

	// ── Build and start HTTP server ───────────────────────────────────────────
	deps := &server.Dependencies{
		Config:      cfg,
		Logger:      logger,
		DB:          db,
		Firestore:   fsSvc,
		Redis:       redisSvc,
		Storage:     storageSvc,
		PubSub:      pubsubSvc,
		Tasks:       tasksSvc,
		BigQuery:    bqSvc,
		Vision:      visionSvc,
		Translation: translateSvc,
		KMS:         kmsSvc,
		Metrics:     metricsSvc,
	}

	srv := server.New(deps)

	// ── Start subscriptions in background ────────────────────────────────────
	go pubsubSvc.StartSubscriptions(ctx)
	go bqSvc.StartFlushLoop(ctx)

	// ── HTTP listener ─────────────────────────────────────────────────────────
	httpServer := &http.Server{
		Addr:         fmt.Sprintf("0.0.0.0:%s", cfg.Port),
		Handler:      srv,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	// Start server in goroutine
	go func() {
		logger.Info("🌐 Server listening", zap.String("addr", httpServer.Addr),
			zap.String("service", cfg.GCP.ServiceName))
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("server error", zap.Error(err))
		}
	}()

	// ── Graceful shutdown ─────────────────────────────────────────────────────
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)
	sig := <-quit

	logger.Info("📴 Shutdown signal received", zap.String("signal", sig.String()))

	// Cloud Run gives 30 seconds before SIGKILL
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 28*time.Second)
	defer shutdownCancel()

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown error", zap.Error(err))
	}

	logger.Info("✅ Server shut down cleanly")
}
