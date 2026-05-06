package pubsub

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"cloud.google.com/go/pubsub"
	"go.uber.org/zap"

	"github.com/your-org/gcp-go-platform/internal/config"
	"github.com/your-org/gcp-go-platform/internal/models"
)

// Service manages Pub/Sub topics and subscriptions.
type Service struct {
	client    *pubsub.Client
	cfg       *config.Config
	logger    *zap.Logger
	topics    map[string]*pubsub.Topic
}

// New creates a new Pub/Sub service and ensures topics exist.
func New(ctx context.Context, cfg *config.Config, logger *zap.Logger) (*Service, error) {
	client, err := pubsub.NewClient(ctx, cfg.GCP.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("creating pubsub client: %w", err)
	}

	svc := &Service{
		client: client,
		cfg:    cfg,
		logger: logger,
		topics: make(map[string]*pubsub.Topic),
	}

	// Ensure all topics and subscriptions exist
	topicIDs := []string{
		cfg.PubSub.ContentTopic,
		cfg.PubSub.AnalyticsTopic,
		cfg.PubSub.NotificationsTopic,
	}

	for _, id := range topicIDs {
		if err := svc.ensureTopic(ctx, id); err != nil {
			client.Close()
			return nil, fmt.Errorf("ensuring topic %s: %w", id, err)
		}
	}

	if err := svc.ensureSubscription(ctx,
		cfg.PubSub.ContentSubscription,
		cfg.PubSub.ContentTopic,
	); err != nil {
		client.Close()
		return nil, fmt.Errorf("ensuring subscription: %w", err)
	}

	logger.Info("✅ Pub/Sub initialized",
		zap.Strings("topics", topicIDs))

	return svc, nil
}

func (s *Service) ensureTopic(ctx context.Context, topicID string) error {
	topic := s.client.Topic(topicID)
	exists, err := topic.Exists(ctx)
	if err != nil {
		return err
	}
	if !exists {
		topic, err = s.client.CreateTopicWithConfig(ctx, topicID, &pubsub.TopicConfig{
			MessageStoragePolicyConfig: pubsub.MessageStoragePolicyConfig{},
			RetentionDuration:          7 * 24 * time.Hour,
		})
		if err != nil {
			return fmt.Errorf("creating topic: %w", err)
		}
		s.logger.Info("Pub/Sub topic created", zap.String("topic", topicID))
	}

	topic.PublishSettings = pubsub.PublishSettings{
		DelayThreshold: 50 * time.Millisecond,
		CountThreshold: 100,
		ByteThreshold:  1e6, // 1 MB
		NumGoroutines:  4,
		Timeout:        60 * time.Second,
	}

	s.topics[topicID] = topic
	return nil
}

func (s *Service) ensureSubscription(ctx context.Context, subID, topicID string) error {
	sub := s.client.Subscription(subID)
	exists, err := sub.Exists(ctx)
	if err != nil {
		return err
	}
	if !exists {
		deadLetterTopic := s.client.Topic(topicID + "-dead-letter")
		if _, err := s.client.CreateTopic(ctx, topicID+"-dead-letter"); err != nil {
			s.logger.Warn("dead letter topic may already exist", zap.Error(err))
		}

		_, err = s.client.CreateSubscription(ctx, subID, pubsub.SubscriptionConfig{
			Topic:                 s.client.Topic(topicID),
			AckDeadline:           60 * time.Second,
			RetainAckedMessages:   false,
			RetentionDuration:     7 * 24 * time.Hour,
			ExpirationPolicy:      pubsub.Never,
			DeadLetterPolicy: &pubsub.DeadLetterPolicy{
				DeadLetterTopic:     deadLetterTopic,
				MaxDeliveryAttempts: 5,
			},
			RetryPolicy: &pubsub.RetryPolicy{
				MinimumBackoff: 10 * time.Second,
				MaximumBackoff: 600 * time.Second,
			},
		})
		if err != nil {
			return fmt.Errorf("creating subscription: %w", err)
		}
		s.logger.Info("Pub/Sub subscription created", zap.String("sub", subID))
	}
	return nil
}

// Publish encodes and publishes a message to the given topic.
func (s *Service) Publish(ctx context.Context, topicID string, msg models.PubSubMessage) (string, error) {
	topic, ok := s.topics[topicID]
	if !ok {
		return "", fmt.Errorf("topic %s not registered", topicID)
	}

	data, err := json.Marshal(msg)
	if err != nil {
		return "", fmt.Errorf("marshalling message: %w", err)
	}

	result := topic.Publish(ctx, &pubsub.Message{
		Data: data,
		Attributes: map[string]string{
			"type":   msg.Type,
			"source": msg.Source,
		},
	})

	msgID, err := result.Get(ctx)
	if err != nil {
		return "", fmt.Errorf("publishing message: %w", err)
	}

	s.logger.Debug("Message published to Pub/Sub",
		zap.String("topic", topicID),
		zap.String("messageId", msgID),
		zap.String("type", msg.Type))

	return msgID, nil
}

// PublishContentEvent publishes a content lifecycle event.
func (s *Service) PublishContentEvent(ctx context.Context, contentID, userID, action string) (string, error) {
	return s.Publish(ctx, s.cfg.PubSub.ContentTopic, models.PubSubMessage{
		Type: fmt.Sprintf("content.%s", action),
		Payload: map[string]string{
			"content_id": contentID,
			"user_id":    userID,
			"action":     action,
		},
		Timestamp: time.Now().Format(time.RFC3339),
		Source:    "content-api",
	})
}

// StartSubscriptions begins consuming messages from all subscriptions.
// Should be called in a goroutine.
func (s *Service) StartSubscriptions(ctx context.Context) {
	sub := s.client.Subscription(s.cfg.PubSub.ContentSubscription)
	sub.ReceiveSettings = pubsub.ReceiveSettings{
		MaxOutstandingMessages: 100,
		MaxOutstandingBytes:    1e9, // 1GB
		NumGoroutines:          4,
	}

	s.logger.Info("Starting Pub/Sub subscription", zap.String("sub", s.cfg.PubSub.ContentSubscription))

	if err := sub.Receive(ctx, func(ctx context.Context, msg *pubsub.Message) {
		s.handleContentMessage(ctx, msg)
	}); err != nil && ctx.Err() == nil {
		s.logger.Error("Pub/Sub subscription error", zap.Error(err))
	}
}

func (s *Service) handleContentMessage(ctx context.Context, msg *pubsub.Message) {
	var event models.PubSubMessage
	if err := json.Unmarshal(msg.Data, &event); err != nil {
		s.logger.Error("Failed to decode Pub/Sub message", zap.Error(err))
		msg.Ack() // Poison pill — ack to prevent infinite retry
		return
	}

	s.logger.Info("Processing content event",
		zap.String("type", event.Type),
		zap.String("messageId", msg.ID))

	// Process downstream side-effects here (search index, notifications, etc.)
	msg.Ack()
}

// Close flushes all pending publishes and shuts down.
func (s *Service) Close() {
	for _, topic := range s.topics {
		topic.Stop()
	}
	if s.client != nil {
		s.client.Close()
	}
}
