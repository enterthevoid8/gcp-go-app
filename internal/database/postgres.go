package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"cloud.google.com/go/cloudsqlconn"
	"cloud.google.com/go/cloudsqlconn/postgres/pgxv5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/your-org/gcp-go-platform/internal/config"
)

// DB wraps a pgxpool connection pool to Cloud SQL PostgreSQL.
type DB struct {
	Pool    *pgxpool.Pool
	cleanup func()
	logger  *zap.Logger
}

// New initialises a connection pool to Cloud SQL PostgreSQL.
// In production: uses Cloud SQL Auth Connector with IAM authentication (no passwords).
// In development: connects via standard TCP to localhost / Cloud SQL Auth Proxy.
func New(ctx context.Context, cfg *config.Config, logger *zap.Logger) (*DB, error) {
	var (
		pool    *pgxpool.Pool
		cleanup func()
		err     error
	)

	if cfg.Env == "production" && cfg.Database.ConnectionName != "" {
		pool, cleanup, err = newCloudSQLPool(ctx, cfg)
	} else {
		pool, err = newLocalPool(ctx, cfg)
		cleanup = func() {}
	}

	if err != nil {
		return nil, fmt.Errorf("creating connection pool: %w", err)
	}

	db := &DB{Pool: pool, cleanup: cleanup, logger: logger}

	// Verify connectivity
	if err := pool.Ping(ctx); err != nil {
		return nil, fmt.Errorf("pinging database: %w", err)
	}

	logger.Info("✅ Cloud SQL PostgreSQL connected",
		zap.String("instance", cfg.Database.ConnectionName),
		zap.String("database", cfg.Database.Name))

	if err := db.migrate(ctx); err != nil {
		return nil, fmt.Errorf("running migrations: %w", err)
	}

	return db, nil
}

// newCloudSQLPool creates a pool using the Cloud SQL Auth Connector.
// IAM auth means no password — the connector handles auth transparently.
func newCloudSQLPool(ctx context.Context, cfg *config.Config) (*pgxpool.Pool, func(), error) {
	// Register the pgx driver with Cloud SQL Auth Connector
	cleanup, err := pgxv5.RegisterDriver("cloudsql-postgres",
		cloudsqlconn.WithIAMAuthN(),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("registering cloud sql driver: %w", err)
	}

	dsn := fmt.Sprintf(
		"host=%s user=%s dbname=%s sslmode=disable",
		cfg.Database.ConnectionName,
		cfg.Database.User,
		cfg.Database.Name,
	)

	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("parsing pool config: %w", err)
	}

	poolCfg.MaxConns = int32(cfg.Database.MaxOpenConns)
	poolCfg.MinConns = int32(cfg.Database.MaxIdleConns)
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnIdleTime = 10 * time.Minute
	poolCfg.HealthCheckPeriod = 1 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		cleanup()
		return nil, nil, err
	}

	return pool, cleanup, nil
}

func newLocalPool(ctx context.Context, cfg *config.Config) (*pgxpool.Pool, error) {
	dsn := fmt.Sprintf(
		"host=%s port=%d user=%s password=%s dbname=%s sslmode=disable",
		cfg.Database.Host, cfg.Database.Port,
		cfg.Database.User, cfg.Database.Password, cfg.Database.Name,
	)

	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	poolCfg.MaxConns = int32(cfg.Database.MaxOpenConns)
	poolCfg.MinConns = int32(cfg.Database.MaxIdleConns)

	return pgxpool.NewWithConfig(ctx, poolCfg)
}

// migrate runs inline schema migrations.
func (db *DB) migrate(ctx context.Context) error {
	migrations := []string{
		`CREATE EXTENSION IF NOT EXISTS "pgcrypto"`,

		`CREATE TABLE IF NOT EXISTS users (
			id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			email         VARCHAR(255) NOT NULL UNIQUE,
			display_name  VARCHAR(255) NOT NULL,
			firebase_uid  VARCHAR(128) UNIQUE,
			is_active     BOOLEAN DEFAULT TRUE,
			metadata      JSONB DEFAULT '{}',
			created_at    TIMESTAMPTZ DEFAULT NOW(),
			updated_at    TIMESTAMPTZ DEFAULT NOW()
		)`,

		`CREATE INDEX IF NOT EXISTS idx_users_email ON users(email)`,
		`CREATE INDEX IF NOT EXISTS idx_users_firebase_uid ON users(firebase_uid)`,

		`CREATE TABLE IF NOT EXISTS content (
			id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			user_id         UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			title           VARCHAR(500) NOT NULL,
			body            TEXT NOT NULL,
			body_encrypted  TEXT,
			status          VARCHAR(50) DEFAULT 'draft',
			language        VARCHAR(10) DEFAULT 'en',
			tags            TEXT[] DEFAULT '{}',
			metadata        JSONB DEFAULT '{}',
			storage_path    VARCHAR(1000),
			published_at    TIMESTAMPTZ,
			created_at      TIMESTAMPTZ DEFAULT NOW(),
			updated_at      TIMESTAMPTZ DEFAULT NOW()
		)`,

		`CREATE INDEX IF NOT EXISTS idx_content_user_id   ON content(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_content_status    ON content(status)`,
		`CREATE INDEX IF NOT EXISTS idx_content_created   ON content(created_at DESC)`,

		`CREATE TABLE IF NOT EXISTS media_assets (
			id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			user_id           UUID NOT NULL REFERENCES users(id),
			filename          VARCHAR(500) NOT NULL,
			original_filename VARCHAR(500) NOT NULL,
			gcs_path          VARCHAR(1000) NOT NULL,
			public_url        VARCHAR(1000),
			file_size         BIGINT NOT NULL,
			mime_type         VARCHAR(100) NOT NULL,
			vision_labels     JSONB DEFAULT '{}',
			is_safe           BOOLEAN DEFAULT TRUE,
			status            VARCHAR(50) DEFAULT 'processing',
			created_at        TIMESTAMPTZ DEFAULT NOW()
		)`,

		`CREATE INDEX IF NOT EXISTS idx_media_user_id ON media_assets(user_id)`,

		`CREATE TABLE IF NOT EXISTS content_translations (
			id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			content_id      UUID NOT NULL REFERENCES content(id) ON DELETE CASCADE,
			language        VARCHAR(10) NOT NULL,
			title           VARCHAR(500) NOT NULL,
			body            TEXT NOT NULL,
			created_at      TIMESTAMPTZ DEFAULT NOW(),
			UNIQUE(content_id, language)
		)`,
	}

	for _, m := range migrations {
		if _, err := db.Pool.Exec(ctx, m); err != nil {
			return fmt.Errorf("migration failed [%s...]: %w", m[:min(40, len(m))], err)
		}
	}

	db.logger.Info("✅ Database migrations complete")
	return nil
}

// Close shuts down the pool and the Cloud SQL connector.
func (db *DB) Close() {
	db.Pool.Close()
	if db.cleanup != nil {
		db.cleanup()
	}
}

// NullableString converts an empty string to sql.NullString.
func NullableString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
