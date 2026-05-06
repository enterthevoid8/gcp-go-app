package observability

import (
	"context"
	"fmt"
	"os"
	"time"

	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"cloud.google.com/go/profiler"
	"contrib.go.opencensus.io/exporter/stackdriver"
	"go.opencensus.io/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/api/option"
	googlepb "google.golang.org/protobuf/types/known/timestamppb"
	metricpb "google.golang.org/genproto/googleapis/api/metric"
	monitoredrespb "google.golang.org/genproto/googleapis/api/monitoredres"

	"github.com/your-org/gcp-go-platform/internal/config"
)

// ── Logger ────────────────────────────────────────────────────────────────────

// NewLogger creates a zap logger configured for Cloud Logging.
// In production: JSON output with GCP severity levels.
// In development: colourised console output.
func NewLogger() (*zap.Logger, error) {
	if os.Getenv("APP_ENV") == "production" {
		// Production: JSON structured logs compatible with Cloud Logging
		encoderCfg := zap.NewProductionEncoderConfig()
		encoderCfg.TimeKey = "timestamp"
		encoderCfg.EncodeTime = zapcore.RFC3339NanoTimeEncoder
		encoderCfg.MessageKey = "message"
		// Map zap levels to Cloud Logging severity
		encoderCfg.LevelKey = "severity"
		encoderCfg.EncodeLevel = gcpLevelEncoder

		cfg := zap.Config{
			Level:       zap.NewAtomicLevelAt(zap.InfoLevel),
			Development: false,
			Sampling: &zap.SamplingConfig{
				Initial:    100,
				Thereafter: 100,
			},
			Encoding:         "json",
			EncoderConfig:    encoderCfg,
			OutputPaths:      []string{"stdout"},
			ErrorOutputPaths: []string{"stderr"},
		}
		return cfg.Build(zap.Fields(
			zap.String("service", os.Getenv("K_SERVICE")),
			zap.String("version", os.Getenv("K_REVISION")),
		))
	}

	// Development: pretty console output
	return zap.NewDevelopment()
}

// gcpLevelEncoder maps zap log levels to Cloud Logging severity strings.
func gcpLevelEncoder(l zapcore.Level, enc zapcore.PrimitiveArrayEncoder) {
	switch l {
	case zapcore.DebugLevel:
		enc.AppendString("DEBUG")
	case zapcore.InfoLevel:
		enc.AppendString("INFO")
	case zapcore.WarnLevel:
		enc.AppendString("WARNING")
	case zapcore.ErrorLevel:
		enc.AppendString("ERROR")
	case zapcore.DPanicLevel, zapcore.PanicLevel, zapcore.FatalLevel:
		enc.AppendString("CRITICAL")
	default:
		enc.AppendString("DEFAULT")
	}
}

// ── Cloud Trace ───────────────────────────────────────────────────────────────

// InitTracing initialises OpenCensus → Stackdriver Cloud Trace exporter.
// Returns a flush function to be deferred in main.
func InitTracing(cfg *config.Config) (func(), error) {
	if cfg.Env != "production" {
		return func() {}, nil
	}

	exporter, err := stackdriver.NewExporter(stackdriver.Options{
		ProjectID: cfg.GCP.ProjectID,
		OnError: func(err error) {
			fmt.Fprintf(os.Stderr, "trace export error: %v\n", err)
		},
	})
	if err != nil {
		return nil, fmt.Errorf("creating stackdriver exporter: %w", err)
	}

	trace.RegisterExporter(exporter)
	// Sample 100% of traces in staging; reduce for high-traffic prod
	trace.ApplyConfig(trace.Config{DefaultSampler: trace.ProbabilitySampler(0.1)})

	return func() {
		exporter.Flush()
	}, nil
}

// ── Cloud Profiler ────────────────────────────────────────────────────────────

// InitProfiler starts the Cloud Profiler agent for continuous CPU + heap profiling.
func InitProfiler(cfg *config.Config) error {
	if cfg.Env != "production" {
		return nil
	}

	return profiler.Start(profiler.Config{
		ProjectID:      cfg.GCP.ProjectID,
		Service:        cfg.GCP.ServiceName,
		ServiceVersion: cfg.GCP.ServiceVersion,
		// Profile both CPU and heap
		MutexProfiling: true,
	})
}

// ── Cloud Monitoring (Custom Metrics) ────────────────────────────────────────

type MetricType string

const (
	MetricAPIRequests        MetricType = "api_requests_total"
	MetricAPILatency         MetricType = "api_request_duration_ms"
	MetricContentCreated     MetricType = "content_created_total"
	MetricMediaUploads       MetricType = "media_uploads_total"
	MetricCacheHits          MetricType = "cache_hits_total"
	MetricCacheMisses        MetricType = "cache_misses_total"
	MetricPubSubPublished    MetricType = "pubsub_messages_published"
	MetricBQEventsWritten    MetricType = "bigquery_events_written"
	MetricTranslationReqs    MetricType = "translation_requests_total"
	MetricVisionAnalysis     MetricType = "vision_analysis_total"
)

// Metrics wraps the Cloud Monitoring client for writing custom metrics.
type Metrics struct {
	client    *monitoring.MetricClient
	projectID string
	env       string
	service   string
	logger    *zap.Logger
}

// NewMetrics creates a Cloud Monitoring client.
func NewMetrics(ctx context.Context, cfg *config.Config, logger *zap.Logger) (*Metrics, error) {
	if cfg.Env != "production" {
		return &Metrics{logger: logger, env: cfg.Env}, nil
	}

	client, err := monitoring.NewMetricClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating monitoring client: %w", err)
	}

	return &Metrics{
		client:    client,
		projectID: cfg.GCP.ProjectID,
		env:       cfg.Env,
		service:   cfg.GCP.ServiceName,
		logger:    logger,
	}, nil
}

// Write sends a single data point to Cloud Monitoring.
func (m *Metrics) Write(ctx context.Context, metric MetricType, value float64, labels map[string]string) {
	if m.client == nil {
		return // no-op in dev
	}

	allLabels := map[string]string{
		"environment": m.env,
		"service":     m.service,
	}
	for k, v := range labels {
		allLabels[k] = v
	}

	now := time.Now()
	req := &monitoringpb.CreateTimeSeriesRequest{
		Name: fmt.Sprintf("projects/%s", m.projectID),
		TimeSeries: []*monitoringpb.TimeSeries{
			{
				Metric: &metricpb.Metric{
					Type:   fmt.Sprintf("custom.googleapis.com/go_platform/%s", metric),
					Labels: allLabels,
				},
				Resource: &monitoredrespb.MonitoredResource{
					Type:   "global",
					Labels: map[string]string{"project_id": m.projectID},
				},
				Points: []*monitoringpb.Point{
					{
						Interval: &monitoringpb.TimeInterval{
							EndTime: googlepb.New(now),
						},
						Value: &monitoringpb.TypedValue{
							Value: &monitoringpb.TypedValue_DoubleValue{DoubleValue: value},
						},
					},
				},
			},
		},
	}

	if err := m.client.CreateTimeSeries(ctx, req); err != nil {
		m.logger.Warn("failed to write metric", zap.String("metric", string(metric)), zap.Error(err))
	}
}

// Inc increments a counter metric by 1.
func (m *Metrics) Inc(ctx context.Context, metric MetricType, labels map[string]string) {
	m.Write(ctx, metric, 1, labels)
}

// Close shuts down the Monitoring client.
func (m *Metrics) Close() {
	if m.client != nil {
		m.client.Close()
	}
}

// TraceFromHeader extracts the Cloud Trace ID from the X-Cloud-Trace-Context header.
func TraceFromHeader(header, projectID string) string {
	if header == "" || projectID == "" {
		return ""
	}
	// Format: TRACE_ID/SPAN_ID;o=TRACE_TRUE
	traceID := header
	for i, c := range header {
		if c == '/' {
			traceID = header[:i]
			break
		}
	}
	return fmt.Sprintf("projects/%s/traces/%s", projectID, traceID)
}
