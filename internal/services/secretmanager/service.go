package secretmanager

import (
	"context"
	"fmt"
	"sync"
	"time"

	sm "cloud.google.com/go/secretmanager/apiv1"
	smpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"

	"github.com/your-org/gcp-go-platform/internal/config"
)

// Service provides access to Google Cloud Secret Manager with caching.
type Service struct {
	client    *sm.Client
	projectID string
	cache     sync.Map // key: string → cacheEntry
	ttl       time.Duration
}

type cacheEntry struct {
	value     string
	expiresAt time.Time
}

// New creates a new Secret Manager service.
func New(ctx context.Context, cfg *config.Config) (*Service, error) {
	client, err := sm.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating secret manager client: %w", err)
	}

	return &Service{
		client:    client,
		projectID: cfg.GCP.ProjectID,
		ttl:       5 * time.Minute,
	}, nil
}

// Get retrieves a secret, using the cache when possible.
func (s *Service) Get(ctx context.Context, name string) (string, error) {
	return s.GetVersion(ctx, name, "latest")
}

// GetVersion retrieves a specific secret version.
func (s *Service) GetVersion(ctx context.Context, name, version string) (string, error) {
	cacheKey := fmt.Sprintf("%s:%s", name, version)

	if v, ok := s.cache.Load(cacheKey); ok {
		entry := v.(cacheEntry)
		if time.Now().Before(entry.expiresAt) {
			return entry.value, nil
		}
		s.cache.Delete(cacheKey)
	}

	req := &smpb.AccessSecretVersionRequest{
		Name: fmt.Sprintf("projects/%s/secrets/%s/versions/%s", s.projectID, name, version),
	}

	result, err := s.client.AccessSecretVersion(ctx, req)
	if err != nil {
		return "", fmt.Errorf("accessing secret %s: %w", name, err)
	}

	val := string(result.Payload.Data)
	s.cache.Store(cacheKey, cacheEntry{
		value:     val,
		expiresAt: time.Now().Add(s.ttl),
	})

	return val, nil
}

// Rotate adds a new version of a secret.
func (s *Service) Rotate(ctx context.Context, name, newValue string) error {
	req := &smpb.AddSecretVersionRequest{
		Parent:  fmt.Sprintf("projects/%s/secrets/%s", s.projectID, name),
		Payload: &smpb.SecretPayload{Data: []byte(newValue)},
	}

	if _, err := s.client.AddSecretVersion(ctx, req); err != nil {
		return fmt.Errorf("rotating secret %s: %w", name, err)
	}

	// Invalidate cache
	s.cache.Delete(fmt.Sprintf("%s:latest", name))
	return nil
}

// Close shuts down the Secret Manager client.
func (s *Service) Close() {
	if s.client != nil {
		s.client.Close()
	}
}
