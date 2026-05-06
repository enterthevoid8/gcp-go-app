package models

import (
	"time"

	"github.com/google/uuid"
)

// User represents a platform user.
type User struct {
	ID          uuid.UUID         `json:"id" db:"id"`
	Email       string            `json:"email" db:"email"`
	DisplayName string            `json:"display_name" db:"display_name"`
	FirebaseUID string            `json:"firebase_uid,omitempty" db:"firebase_uid"`
	IsActive    bool              `json:"is_active" db:"is_active"`
	Metadata    map[string]any    `json:"metadata" db:"metadata"`
	CreatedAt   time.Time         `json:"created_at" db:"created_at"`
	UpdatedAt   time.Time         `json:"updated_at" db:"updated_at"`
}

// Content represents a piece of user-created content.
type Content struct {
	ID            uuid.UUID      `json:"id" db:"id"`
	UserID        uuid.UUID      `json:"user_id" db:"user_id"`
	Title         string         `json:"title" db:"title"`
	Body          string         `json:"body" db:"body"`
	BodyEncrypted *string        `json:"-" db:"body_encrypted"`
	Status        string         `json:"status" db:"status"`
	Language      string         `json:"language" db:"language"`
	Tags          []string       `json:"tags" db:"tags"`
	Metadata      map[string]any `json:"metadata" db:"metadata"`
	StoragePath   *string        `json:"storage_path,omitempty" db:"storage_path"`
	PublishedAt   *time.Time     `json:"published_at,omitempty" db:"published_at"`
	CreatedAt     time.Time      `json:"created_at" db:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at" db:"updated_at"`
}

// MediaAsset represents an uploaded media file.
type MediaAsset struct {
	ID               uuid.UUID      `json:"id" db:"id"`
	UserID           uuid.UUID      `json:"user_id" db:"user_id"`
	Filename         string         `json:"filename" db:"filename"`
	OriginalFilename string         `json:"original_filename" db:"original_filename"`
	GCSPath          string         `json:"gcs_path" db:"gcs_path"`
	PublicURL        *string        `json:"public_url,omitempty" db:"public_url"`
	FileSize         int64          `json:"file_size" db:"file_size"`
	MimeType         string         `json:"mime_type" db:"mime_type"`
	VisionLabels     map[string]any `json:"vision_labels,omitempty" db:"vision_labels"`
	IsSafe           bool           `json:"is_safe" db:"is_safe"`
	Status           string         `json:"status" db:"status"`
	CreatedAt        time.Time      `json:"created_at" db:"created_at"`
}

// ContentTranslation stores a translated version of content.
type ContentTranslation struct {
	ID        uuid.UUID `json:"id" db:"id"`
	ContentID uuid.UUID `json:"content_id" db:"content_id"`
	Language  string    `json:"language" db:"language"`
	Title     string    `json:"title" db:"title"`
	Body      string    `json:"body" db:"body"`
	CreatedAt time.Time `json:"created_at" db:"created_at"`
}

// AnalyticsEvent is streamed to BigQuery.
type AnalyticsEvent struct {
	EventID       string         `json:"event_id" bigquery:"event_id"`
	UserID        string         `json:"user_id" bigquery:"user_id"`
	SessionID     string         `json:"session_id,omitempty" bigquery:"session_id"`
	EventName     string         `json:"event_name" bigquery:"event_name"`
	EventCategory string         `json:"event_category" bigquery:"event_category"`
	Properties    string         `json:"properties" bigquery:"properties"` // JSON string
	PageURL       string         `json:"page_url,omitempty" bigquery:"page_url"`
	UserAgent     string         `json:"user_agent,omitempty" bigquery:"user_agent"`
	IPAddress     string         `json:"ip_address,omitempty" bigquery:"ip_address"`
	Country       string         `json:"country,omitempty" bigquery:"country"`
	CreatedAt     time.Time      `json:"created_at" bigquery:"created_at"`
}

// TaskPayload is the body of a Cloud Tasks message.
type TaskPayload struct {
	Type    string         `json:"type"`
	Data    map[string]any `json:"data"`
	UserID  string         `json:"user_id,omitempty"`
	TraceID string         `json:"trace_id,omitempty"`
}

// PubSubMessage wraps a Pub/Sub payload with metadata.
type PubSubMessage struct {
	Type      string `json:"type"`
	Payload   any    `json:"payload"`
	Timestamp string `json:"timestamp"`
	Source    string `json:"source"`
	TraceID   string `json:"trace_id,omitempty"`
}

// AuthUser holds the verified Firebase Auth claims.
type AuthUser struct {
	UID         string
	Email       string
	DisplayName string
	Roles       []string
	DBUserID    string
}

// Pagination holds pagination parameters.
type Pagination struct {
	Page  int `json:"page"`
	Limit int `json:"limit"`
	Total int `json:"total"`
	Pages int `json:"pages"`
}
