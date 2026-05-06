package config

import (
	"context"
	"fmt"
	"os"
	"strconv"

	secretmanagerpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	sm "cloud.google.com/go/secretmanager/apiv1"
	"go.uber.org/zap"
)

// Config holds all application configuration.
// Sensitive values are loaded from Cloud Secret Manager in production.
type Config struct {
	Port string
	Env  string

	GCP struct {
		ProjectID      string
		Region         string
		ServiceName    string
		ServiceVersion string
		ServiceAccount string
	}

	Database struct {
		ConnectionName string // Cloud SQL instance connection name
		Host           string
		Port           int
		Name           string
		User           string
		Password       string
		MaxOpenConns   int
		MaxIdleConns   int
	}

	Redis struct {
		Host     string
		Port     int
		Password string
		TLS      bool
	}

	Storage struct {
		UploadsBucket string
		PublicBucket  string
		ExportsBucket string
		CDNBaseURL    string
	}

	PubSub struct {
		ContentTopic        string
		AnalyticsTopic      string
		NotificationsTopic  string
		ContentSubscription string
	}

	Tasks struct {
		QueueID   string
		Location  string
		WorkerURL string
	}

	BigQuery struct {
		DatasetID    string
		EventsTable  string
		MetricsTable string
	}

	KMS struct {
		KeyRingID string
		KeyID     string
		Location  string
	}

	Firebase struct {
		ProjectID string
	}
}

// Load reads config from environment variables.
// In production, secrets are fetched from Secret Manager.
func Load(ctx context.Context, logger *zap.Logger) (*Config, error) {
	cfg := &Config{}

	cfg.Port = getEnv("PORT", "8080")
	cfg.Env = getEnv("APP_ENV", "development")

	cfg.GCP.ProjectID = mustEnv("GCP_PROJECT_ID")
	cfg.GCP.Region = getEnv("GCP_REGION", "us-central1")
	cfg.GCP.ServiceName = getEnv("K_SERVICE", "gcp-go-platform")
	cfg.GCP.ServiceVersion = getEnv("K_REVISION", "1.0.0")
	cfg.GCP.ServiceAccount = getEnv("GCP_SERVICE_ACCOUNT", "")

	cfg.Database.ConnectionName = getEnv("CLOUD_SQL_CONNECTION_NAME", "")
	cfg.Database.Host = getEnv("DB_HOST", "127.0.0.1")
	cfg.Database.Port = getEnvInt("DB_PORT", 5432)
	cfg.Database.Name = getEnv("DB_NAME", "gcp_platform")
	cfg.Database.User = getEnv("DB_USER", "postgres")
	cfg.Database.Password = getEnv("DB_PASSWORD", "")
	cfg.Database.MaxOpenConns = getEnvInt("DB_MAX_OPEN_CONNS", 25)
	cfg.Database.MaxIdleConns = getEnvInt("DB_MAX_IDLE_CONNS", 5)

	cfg.Redis.Host = getEnv("REDIS_HOST", "127.0.0.1")
	cfg.Redis.Port = getEnvInt("REDIS_PORT", 6379)
	cfg.Redis.Password = getEnv("REDIS_PASSWORD", "")
	cfg.Redis.TLS = cfg.Env == "production"

	cfg.Storage.UploadsBucket = getEnv("GCS_UPLOADS_BUCKET", cfg.GCP.ProjectID+"-uploads")
	cfg.Storage.PublicBucket = getEnv("GCS_PUBLIC_BUCKET", cfg.GCP.ProjectID+"-public")
	cfg.Storage.ExportsBucket = getEnv("GCS_EXPORTS_BUCKET", cfg.GCP.ProjectID+"-exports")
	cfg.Storage.CDNBaseURL = getEnv("CDN_BASE_URL", "")

	cfg.PubSub.ContentTopic = getEnv("PUBSUB_CONTENT_TOPIC", "content-events")
	cfg.PubSub.AnalyticsTopic = getEnv("PUBSUB_ANALYTICS_TOPIC", "analytics-events")
	cfg.PubSub.NotificationsTopic = getEnv("PUBSUB_NOTIFICATIONS_TOPIC", "notifications")
	cfg.PubSub.ContentSubscription = getEnv("PUBSUB_CONTENT_SUB", "content-events-sub")

	cfg.Tasks.QueueID = getEnv("CLOUD_TASKS_QUEUE", "content-processing")
	cfg.Tasks.Location = getEnv("CLOUD_TASKS_LOCATION", cfg.GCP.Region)
	cfg.Tasks.WorkerURL = getEnv("CLOUD_TASKS_WORKER_URL", "")

	cfg.BigQuery.DatasetID = getEnv("BQ_DATASET_ID", "go_platform_analytics")
	cfg.BigQuery.EventsTable = getEnv("BQ_EVENTS_TABLE", "events")
	cfg.BigQuery.MetricsTable = getEnv("BQ_METRICS_TABLE", "metrics")

	cfg.KMS.KeyRingID = getEnv("KMS_KEY_RING_ID", "go-platform-keyring")
	cfg.KMS.KeyID = getEnv("KMS_KEY_ID", "data-encryption-key")
	cfg.KMS.Location = getEnv("KMS_LOCATION", "global")

	cfg.Firebase.ProjectID = getEnv("FIREBASE_PROJECT_ID", cfg.GCP.ProjectID)

	// Load secrets from Secret Manager in production
	if cfg.Env == "production" {
		logger.Info("Loading secrets from Cloud Secret Manager...")
		if err := loadSecrets(ctx, cfg); err != nil {
			return nil, fmt.Errorf("loading secrets: %w", err)
		}
		logger.Info("✅ Secrets loaded from Secret Manager")
	}

	return cfg, nil
}

func loadSecrets(ctx context.Context, cfg *Config) error {
	client, err := sm.NewClient(ctx)
	if err != nil {
		return fmt.Errorf("creating secret manager client: %w", err)
	}
	defer client.Close()

	secrets := map[string]*string{
		"db-password":    &cfg.Database.Password,
		"redis-password": &cfg.Redis.Password,
	}

	for name, dest := range secrets {
		val, err := accessSecret(ctx, client, cfg.GCP.ProjectID, name)
		if err != nil {
			return fmt.Errorf("accessing secret %s: %w", name, err)
		}
		*dest = val
	}
	return nil
}

func accessSecret(ctx context.Context, client *sm.Client, project, name string) (string, error) {
	req := &secretmanagerpb.AccessSecretVersionRequest{
		Name: fmt.Sprintf("projects/%s/secrets/%s/versions/latest", project, name),
	}
	result, err := client.AccessSecretVersion(ctx, req)
	if err != nil {
		return "", err
	}
	return string(result.Payload.Data), nil
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func mustEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		panic(fmt.Sprintf("required environment variable %s is not set", key))
	}
	return v
}

func getEnvInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return fallback
}
