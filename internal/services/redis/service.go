package redis

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/your-org/gcp-go-platform/internal/config"
)

// Service wraps the Redis client for Memorystore operations.
type Service struct {
	client *redis.Client
	logger *zap.Logger
}

// New connects to Google Cloud Memorystore (Redis).
func New(cfg *config.Config, logger *zap.Logger) (*Service, error) {
	opts := &redis.Options{
		Addr:         fmt.Sprintf("%s:%d", cfg.Redis.Host, cfg.Redis.Port),
		Password:     cfg.Redis.Password,
		DB:           0,
		DialTimeout:  10 * time.Second,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
		PoolSize:     20,
		MinIdleConns: 5,
		MaxRetries:   3,
		MinRetryBackoff: 100 * time.Millisecond,
		MaxRetryBackoff: 3 * time.Second,
	}

	if cfg.Redis.TLS {
		opts.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}

	client := redis.NewClient(opts)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := client.Ping(ctx).Err(); err != nil {
		return nil, fmt.Errorf("pinging redis: %w", err)
	}

	logger.Info("✅ Memorystore Redis connected",
		zap.String("addr", opts.Addr))

	return &Service{client: client, logger: logger}, nil
}

// ── Cache helpers ─────────────────────────────────────────────────────────────

// Get retrieves a JSON-encoded value from cache.
func (s *Service) Get(ctx context.Context, key string, dest any) error {
	val, err := s.client.Get(ctx, key).Result()
	if err != nil {
		return err // redis.Nil means cache miss
	}
	return json.Unmarshal([]byte(val), dest)
}

// Set stores a JSON-encoded value with an optional TTL.
func (s *Service) Set(ctx context.Context, key string, value any, ttl time.Duration) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("marshalling cache value: %w", err)
	}
	return s.client.Set(ctx, key, data, ttl).Err()
}

// GetOrSet implements the cache-aside pattern.
// Returns the cached value if present, otherwise calls fetch, stores result and returns it.
func (s *Service) GetOrSet(ctx context.Context, key string, dest any, ttl time.Duration, fetch func() (any, error)) error {
	err := s.Get(ctx, key, dest)
	if err == nil {
		return nil // cache hit
	}
	if err != redis.Nil {
		s.logger.Warn("cache read error", zap.String("key", key), zap.Error(err))
	}

	// Cache miss — fetch from source
	value, err := fetch()
	if err != nil {
		return err
	}

	// Populate dest
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, dest); err != nil {
		return err
	}

	// Store in cache (non-blocking — don't fail the request on cache write error)
	if err := s.Set(ctx, key, value, ttl); err != nil {
		s.logger.Warn("cache write error", zap.String("key", key), zap.Error(err))
	}

	return nil
}

// Delete removes one or more keys from cache.
func (s *Service) Delete(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	return s.client.Del(ctx, keys...).Err()
}

// InvalidatePattern deletes all keys matching a glob pattern using SCAN.
func (s *Service) InvalidatePattern(ctx context.Context, pattern string) error {
	var cursor uint64
	for {
		keys, nextCursor, err := s.client.Scan(ctx, cursor, pattern, 100).Result()
		if err != nil {
			return fmt.Errorf("scanning keys: %w", err)
		}
		if len(keys) > 0 {
			if err := s.client.Del(ctx, keys...).Err(); err != nil {
				return err
			}
		}
		cursor = nextCursor
		if cursor == 0 {
			break
		}
	}
	return nil
}

// ── Distributed Lock (SET NX EX) ──────────────────────────────────────────────

// AcquireLock attempts to acquire a distributed lock.
// Returns the lock token (used to release) or "" if lock is already held.
func (s *Service) AcquireLock(ctx context.Context, lockName string, ttl time.Duration) (string, error) {
	token := fmt.Sprintf("%d-%d", time.Now().UnixNano(), time.Now().UnixMicro())
	key := fmt.Sprintf("lock:%s", lockName)

	ok, err := s.client.SetNX(ctx, key, token, ttl).Result()
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil // Lock already held
	}
	return token, nil
}

// ReleaseLock releases a lock using an atomic Lua script.
func (s *Service) ReleaseLock(ctx context.Context, lockName, token string) error {
	key := fmt.Sprintf("lock:%s", lockName)
	script := redis.NewScript(`
		if redis.call("get", KEYS[1]) == ARGV[1] then
			return redis.call("del", KEYS[1])
		else
			return 0
		end
	`)
	return script.Run(ctx, s.client, []string{key}, token).Err()
}

// ── Rate Limiting ─────────────────────────────────────────────────────────────

// RateLimit checks and increments a sliding window rate limiter.
// Returns current count and whether the limit has been exceeded.
func (s *Service) RateLimit(ctx context.Context, key string, max int64, window time.Duration) (int64, bool, error) {
	pipe := s.client.TxPipeline()
	incr := pipe.Incr(ctx, key)
	pipe.Expire(ctx, key, window)

	if _, err := pipe.Exec(ctx); err != nil {
		return 0, false, err
	}

	count := incr.Val()
	return count, count > max, nil
}

// Ping checks the Redis connection.
func (s *Service) Ping(ctx context.Context) error {
	return s.client.Ping(ctx).Err()
}

// Close shuts down the Redis client.
func (s *Service) Close() {
	if s.client != nil {
		s.client.Close()
	}
}
