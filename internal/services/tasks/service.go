package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	cloudtasks "cloud.google.com/go/cloudtasks/apiv2"
	taskspb "cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/your-org/gcp-go-platform/internal/config"
	"github.com/your-org/gcp-go-platform/internal/models"
)

// Service manages Cloud Tasks queue operations.
type Service struct {
	client    *cloudtasks.Client
	cfg       *config.Config
	queuePath string
	logger    *zap.Logger
}

// New creates a new Cloud Tasks service.
func New(ctx context.Context, cfg *config.Config, logger *zap.Logger) (*Service, error) {
	client, err := cloudtasks.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating cloud tasks client: %w", err)
	}

	queuePath := fmt.Sprintf("projects/%s/locations/%s/queues/%s",
		cfg.GCP.ProjectID, cfg.Tasks.Location, cfg.Tasks.QueueID)

	return &Service{
		client:    client,
		cfg:       cfg,
		queuePath: queuePath,
		logger:    logger,
	}, nil
}

// EnqueueOptions controls task scheduling.
type EnqueueOptions struct {
	DelaySeconds    int
	DeadlineSeconds int
	ScheduleAt      *time.Time
}

// Enqueue adds a task to the Cloud Tasks queue.
// The task worker URL receives the payload via HTTP POST.
func (s *Service) Enqueue(ctx context.Context, payload models.TaskPayload, opts EnqueueOptions) (string, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshalling task payload: %w", err)
	}

	taskID := fmt.Sprintf("%s-%s", payload.Type, uuid.New().String())
	taskName := fmt.Sprintf("%s/tasks/%s", s.queuePath, taskID)

	task := &taskspb.Task{
		Name: taskName,
		MessageType: &taskspb.Task_HttpRequest{
			HttpRequest: &taskspb.HttpRequest{
				HttpMethod: taskspb.HttpMethod_POST,
				Url:        s.cfg.Tasks.WorkerURL,
				Headers: map[string]string{
					"Content-Type": "application/json",
					"X-Task-Type":  payload.Type,
				},
				Body: data,
				AuthorizationHeader: &taskspb.HttpRequest_OidcToken{
					OidcToken: &taskspb.OidcToken{
						ServiceAccountEmail: s.cfg.GCP.ServiceAccount,
						Audience:            s.cfg.Tasks.WorkerURL,
					},
				},
			},
		},
		DispatchDeadline: durationpb.New(time.Duration(
			max(opts.DeadlineSeconds, 1800)) * time.Second),
	}

	if opts.ScheduleAt != nil {
		task.ScheduleTime = timestamppb.New(*opts.ScheduleAt)
	} else if opts.DelaySeconds > 0 {
		task.ScheduleTime = timestamppb.New(time.Now().Add(
			time.Duration(opts.DelaySeconds) * time.Second))
	}

	resp, err := s.client.CreateTask(ctx, &taskspb.CreateTaskRequest{
		Parent: s.queuePath,
		Task:   task,
	})
	if err != nil {
		return "", fmt.Errorf("creating task: %w", err)
	}

	s.logger.Info("Task enqueued",
		zap.String("taskName", resp.Name),
		zap.String("type", payload.Type),
		zap.Int("delaySeconds", opts.DelaySeconds))

	return resp.Name, nil
}

// EnqueueMediaProcessing enqueues async media analysis.
func (s *Service) EnqueueMediaProcessing(ctx context.Context, mediaID, userID, gcsPath, mimeType string) (string, error) {
	return s.Enqueue(ctx, models.TaskPayload{
		Type:    "process_media",
		UserID:  userID,
		TraceID: uuid.New().String(),
		Data: map[string]any{
			"media_id":  mediaID,
			"gcs_path":  gcsPath,
			"mime_type": mimeType,
		},
	}, EnqueueOptions{})
}

// EnqueueContentIndex enqueues search indexing.
func (s *Service) EnqueueContentIndex(ctx context.Context, contentID, userID string) (string, error) {
	return s.Enqueue(ctx, models.TaskPayload{
		Type:   "index_content",
		UserID: userID,
		Data:   map[string]any{"content_id": contentID},
	}, EnqueueOptions{})
}

// EnqueueExport enqueues a report export, optionally scheduled.
func (s *Service) EnqueueExport(ctx context.Context, reportType, userID string, params map[string]any, at *time.Time) (string, error) {
	return s.Enqueue(ctx, models.TaskPayload{
		Type:   "export_report",
		UserID: userID,
		Data:   map[string]any{"report_type": reportType, "params": params},
	}, EnqueueOptions{ScheduleAt: at})
}

// GetQueueStats returns queue metadata.
func (s *Service) GetQueueStats(ctx context.Context) (*taskspb.Queue, error) {
	return s.client.GetQueue(ctx, &taskspb.GetQueueRequest{Name: s.queuePath})
}

// Close shuts down the Cloud Tasks client.
func (s *Service) Close() {
	if s.client != nil {
		s.client.Close()
	}
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
