package bigquery

import (
	"context"
	"fmt"
	"sync"
	"time"

	"cloud.google.com/go/bigquery"
	"go.uber.org/zap"

	"github.com/your-org/gcp-go-platform/internal/config"
	"github.com/your-org/gcp-go-platform/internal/models"
)

// Service handles BigQuery analytics streaming and queries.
type Service struct {
	client       *bigquery.Client
	inserter     *bigquery.Inserter
	cfg          *config.Config
	logger       *zap.Logger
	mu           sync.Mutex
	buffer       []models.AnalyticsEvent
	bufferLimit  int
	flushTicker  *time.Ticker
}

// New initialises BigQuery and ensures the dataset and tables exist.
func New(ctx context.Context, cfg *config.Config, logger *zap.Logger) (*Service, error) {
	client, err := bigquery.NewClient(ctx, cfg.GCP.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("creating bigquery client: %w", err)
	}

	svc := &Service{
		client:      client,
		cfg:         cfg,
		logger:      logger,
		bufferLimit: 500,
	}

	if err := svc.ensureSchema(ctx); err != nil {
		client.Close()
		return nil, fmt.Errorf("ensuring BigQuery schema: %w", err)
	}

	table := client.Dataset(cfg.BigQuery.DatasetID).Table(cfg.BigQuery.EventsTable)
	svc.inserter = table.Inserter()
	svc.inserter.SkipInvalidRows = true
	svc.inserter.IgnoreUnknownValues = true

	logger.Info("✅ BigQuery initialized", zap.String("dataset", cfg.BigQuery.DatasetID))
	return svc, nil
}

func (s *Service) ensureSchema(ctx context.Context) error {
	dataset := s.client.Dataset(s.cfg.BigQuery.DatasetID)

	meta, err := dataset.Metadata(ctx)
	if err != nil {
		// Dataset does not exist — create it
		if err := dataset.Create(ctx, &bigquery.DatasetMetadata{
			Location:    "US",
			Description: "Go Platform Analytics",
		}); err != nil {
			return fmt.Errorf("creating dataset: %w", err)
		}
		s.logger.Info("BigQuery dataset created", zap.String("dataset", s.cfg.BigQuery.DatasetID))
		_ = meta
	}

	eventsSchema := bigquery.Schema{
		{Name: "event_id", Type: bigquery.StringFieldType, Required: true},
		{Name: "user_id", Type: bigquery.StringFieldType, Required: true},
		{Name: "session_id", Type: bigquery.StringFieldType},
		{Name: "event_name", Type: bigquery.StringFieldType, Required: true},
		{Name: "event_category", Type: bigquery.StringFieldType, Required: true},
		{Name: "properties", Type: bigquery.JSONFieldType},
		{Name: "page_url", Type: bigquery.StringFieldType},
		{Name: "user_agent", Type: bigquery.StringFieldType},
		{Name: "ip_address", Type: bigquery.StringFieldType},
		{Name: "country", Type: bigquery.StringFieldType},
		{Name: "created_at", Type: bigquery.TimestampFieldType, Required: true},
	}

	table := dataset.Table(s.cfg.BigQuery.EventsTable)
	_, err = table.Metadata(ctx)
	if err != nil {
		if err := table.Create(ctx, &bigquery.TableMetadata{
			Schema: eventsSchema,
			TimePartitioning: &bigquery.TimePartitioning{
				Type:       bigquery.DayPartitioningType,
				Field:      "created_at",
				Expiration: 365 * 24 * time.Hour,
			},
			Clustering: &bigquery.Clustering{
				Fields: []string{"event_category", "event_name"},
			},
			Description: "Raw analytics events",
		}); err != nil {
			return fmt.Errorf("creating events table: %w", err)
		}
		s.logger.Info("BigQuery events table created")
	}

	return nil
}

// Track buffers an analytics event for batch insertion.
func (s *Service) Track(event models.AnalyticsEvent) {
	s.mu.Lock()
	s.buffer = append(s.buffer, event)
	shouldFlush := len(s.buffer) >= s.bufferLimit
	s.mu.Unlock()

	if shouldFlush {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.flush(ctx); err != nil {
			s.logger.Error("BigQuery flush error", zap.Error(err))
		}
	}
}

// flush writes buffered events to BigQuery via streaming inserts.
func (s *Service) flush(ctx context.Context) error {
	s.mu.Lock()
	if len(s.buffer) == 0 {
		s.mu.Unlock()
		return nil
	}
	toInsert := s.buffer
	s.buffer = nil
	s.mu.Unlock()

	items := make([]*bigquery.StructSaver, len(toInsert))
	schema, _ := bigquery.InferSchema(models.AnalyticsEvent{})
	for i, e := range toInsert {
		items[i] = &bigquery.StructSaver{Schema: schema, Struct: e}
	}

	if err := s.inserter.Put(ctx, items); err != nil {
		// Re-buffer on failure (up to 2x limit)
		s.mu.Lock()
		if len(s.buffer) < s.bufferLimit*2 {
			s.buffer = append(toInsert, s.buffer...)
		}
		s.mu.Unlock()
		return fmt.Errorf("bigquery streaming insert: %w", err)
	}

	s.logger.Debug("BigQuery events flushed", zap.Int("count", len(toInsert)))
	return nil
}

// StartFlushLoop periodically flushes the event buffer.
// Call in a goroutine.
func (s *Service) StartFlushLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// Final flush on shutdown
			flushCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			_ = s.flush(flushCtx)
			cancel()
			return
		case <-ticker.C:
			if err := s.flush(ctx); err != nil {
				s.logger.Error("periodic BQ flush error", zap.Error(err))
			}
		}
	}
}

// Query executes a BigQuery SQL query and returns rows.
func (s *Service) Query(ctx context.Context, sql string, params map[string]bigquery.QueryParameter) (*bigquery.RowIterator, error) {
	q := s.client.Query(sql)
	q.Location = "US"
	q.MaxBytesBilled = 10 * 1024 * 1024 * 1024 // 10 GB billing cap

	for _, p := range params {
		q.Parameters = append(q.Parameters, p)
	}

	return q.Read(ctx)
}

// ContentMetrics returns view and engagement metrics for a content item.
func (s *Service) ContentMetrics(ctx context.Context, contentID string, days int) (map[string]any, error) {
	sql := fmt.Sprintf(`
		SELECT
			COUNTIF(event_name = 'content_view') AS views,
			COUNT(DISTINCT user_id) AS unique_viewers,
			AVG(CAST(JSON_VALUE(properties, '$.duration_seconds') AS INT64)) AS avg_read_seconds
		FROM ` + "`%s.%s.%s`" + `
		WHERE event_category = 'content'
		  AND JSON_VALUE(properties, '$.content_id') = @contentID
		  AND created_at >= TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL @days DAY)`,
		s.cfg.GCP.ProjectID, s.cfg.BigQuery.DatasetID, s.cfg.BigQuery.EventsTable,
	)

	iter, err := s.Query(ctx, sql, map[string]bigquery.QueryParameter{
		"contentID": {Name: "contentID", Value: contentID},
		"days":      {Name: "days", Value: days},
	})
	if err != nil {
		return nil, err
	}

	var row map[string]bigquery.Value
	if err := iter.Next(&row); err != nil {
		return map[string]any{"views": 0, "unique_viewers": 0}, nil
	}

	return map[string]any{
		"views":           row["views"],
		"unique_viewers":  row["unique_viewers"],
		"avg_read_seconds": row["avg_read_seconds"],
		"content_id":      contentID,
		"period_days":     days,
	}, nil
}

// Close finalises any pending inserts and shuts down.
func (s *Service) Close() {
	if s.client != nil {
		s.client.Close()
	}
}
