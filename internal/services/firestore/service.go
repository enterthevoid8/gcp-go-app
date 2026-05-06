package firestore

import (
	"context"
	"fmt"
	"math/rand"
	"time"

	"cloud.google.com/go/firestore"
	"go.uber.org/zap"
	"google.golang.org/api/iterator"

	"github.com/your-org/gcp-go-platform/internal/config"
)

// Service provides Firestore operations for real-time features.
type Service struct {
	client *firestore.Client
	logger *zap.Logger
}

// ActivityEvent represents a user activity record.
type ActivityEvent struct {
	ID           string         `firestore:"-"`
	UserID       string         `firestore:"user_id"`
	Type         string         `firestore:"type"`
	ResourceID   string         `firestore:"resource_id,omitempty"`
	ResourceType string         `firestore:"resource_type,omitempty"`
	Metadata     map[string]any `firestore:"metadata,omitempty"`
	CreatedAt    time.Time      `firestore:"created_at,serverTimestamp"`
}

// Draft represents an autosaved content draft.
type Draft struct {
	ContentID string    `firestore:"content_id"`
	UserID    string    `firestore:"user_id"`
	Title     string    `firestore:"title"`
	Body      string    `firestore:"body"`
	Version   int       `firestore:"version"`
	SavedAt   time.Time `firestore:"saved_at,serverTimestamp"`
}

// New creates a new Firestore service.
func New(ctx context.Context, cfg *config.Config, logger *zap.Logger) (*Service, error) {
	client, err := firestore.NewClient(ctx, cfg.GCP.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("creating firestore client: %w", err)
	}

	// Health check
	_, err = client.Collection("_health").Doc("check").Set(ctx, map[string]any{
		"timestamp": firestore.ServerTimestamp,
	})
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("firestore health check failed: %w", err)
	}

	logger.Info("✅ Firestore connected", zap.String("project", cfg.GCP.ProjectID))
	return &Service{client: client, logger: logger}, nil
}

// ── Activity Feed ─────────────────────────────────────────────────────────────

// RecordActivity writes an activity event to Firestore.
func (s *Service) RecordActivity(ctx context.Context, event ActivityEvent) (string, error) {
	ref := s.client.Collection("activity_feed").NewDoc()
	event.CreatedAt = time.Now()

	if _, err := ref.Set(ctx, event); err != nil {
		return "", fmt.Errorf("recording activity: %w", err)
	}
	return ref.ID, nil
}

// GetUserActivity retrieves recent activity events for a user.
func (s *Service) GetUserActivity(ctx context.Context, userID string, limit int) ([]ActivityEvent, error) {
	iter := s.client.Collection("activity_feed").
		Where("user_id", "==", userID).
		OrderBy("created_at", firestore.Desc).
		Limit(limit).
		Documents(ctx)
	defer iter.Stop()

	var events []ActivityEvent
	for {
		doc, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("iterating activity: %w", err)
		}

		var event ActivityEvent
		if err := doc.DataTo(&event); err != nil {
			s.logger.Warn("failed to decode activity", zap.Error(err))
			continue
		}
		event.ID = doc.Ref.ID
		events = append(events, event)
	}
	return events, nil
}

// ── Drafts ────────────────────────────────────────────────────────────────────

// SaveDraft performs an atomic save using a Firestore transaction.
// Increments the version counter on every save.
func (s *Service) SaveDraft(ctx context.Context, contentID, userID, title, body string) (int, error) {
	draftRef := s.client.Collection("drafts").Doc(contentID)

	var newVersion int
	err := s.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		doc, err := tx.Get(draftRef)
		currentVersion := 0
		if err == nil {
			if v, ok := doc.Data()["version"].(int64); ok {
				currentVersion = int(v)
			}
		}

		newVersion = currentVersion + 1
		return tx.Set(draftRef, Draft{
			ContentID: contentID,
			UserID:    userID,
			Title:     title,
			Body:      body,
			Version:   newVersion,
			SavedAt:   time.Now(),
		})
	})

	if err != nil {
		return 0, fmt.Errorf("saving draft: %w", err)
	}
	return newVersion, nil
}

// GetDraft retrieves a saved draft.
func (s *Service) GetDraft(ctx context.Context, contentID string) (*Draft, error) {
	doc, err := s.client.Collection("drafts").Doc(contentID).Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("getting draft: %w", err)
	}
	var draft Draft
	if err := doc.DataTo(&draft); err != nil {
		return nil, err
	}
	return &draft, nil
}

// ── User Presence ─────────────────────────────────────────────────────────────

// UpdatePresence updates a user's online status.
func (s *Service) UpdatePresence(ctx context.Context, userID, status, currentPage string) error {
	_, err := s.client.Collection("presence").Doc(userID).Set(ctx, map[string]any{
		"user_id":      userID,
		"status":       status,
		"current_page": currentPage,
		"last_seen":    firestore.ServerTimestamp,
	}, firestore.MergeAll)
	return err
}

// ── Distributed Counters ──────────────────────────────────────────────────────

const defaultShards = 10

// IncrementCounter uses Firestore sharding to handle high write throughput.
func (s *Service) IncrementCounter(ctx context.Context, counterName string) error {
	shardID := rand.Intn(defaultShards)
	ref := s.client.Collection("counters").Doc(counterName).
		Collection("shards").Doc(fmt.Sprintf("%d", shardID))

	_, err := ref.Set(ctx, map[string]any{
		"count": firestore.Increment(1),
	}, firestore.MergeAll)
	return err
}

// GetCount sums all shards to return the total counter value.
func (s *Service) GetCount(ctx context.Context, counterName string) (int64, error) {
	iter := s.client.Collection("counters").Doc(counterName).
		Collection("shards").Documents(ctx)
	defer iter.Stop()

	var total int64
	for {
		doc, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return 0, err
		}
		if count, ok := doc.Data()["count"].(int64); ok {
			total += count
		}
	}
	return total, nil
}

// Close shuts down the Firestore client.
func (s *Service) Close() {
	if s.client != nil {
		s.client.Close()
	}
}
