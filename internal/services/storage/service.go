package storage

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/your-org/gcp-go-platform/internal/config"
)

// Service provides Cloud Storage operations.
type Service struct {
	client        *storage.Client
	uploadsBucket string
	publicBucket  string
	exportsBucket string
	cdnBaseURL    string
	logger        *zap.Logger
}

// UploadResult holds the result of a successful upload.
type UploadResult struct {
	ObjectPath  string
	Bucket      string
	PublicURL   string
	Size        int64
	ContentType string
}

// New creates a new Cloud Storage service.
func New(ctx context.Context, cfg *config.Config, logger *zap.Logger) (*Service, error) {
	client, err := storage.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating storage client: %w", err)
	}

	return &Service{
		client:        client,
		uploadsBucket: cfg.Storage.UploadsBucket,
		publicBucket:  cfg.Storage.PublicBucket,
		exportsBucket: cfg.Storage.ExportsBucket,
		cdnBaseURL:    cfg.Storage.CDNBaseURL,
		logger:        logger,
	}, nil
}

// Upload writes data to Cloud Storage under {userID}/{date}/{uuid}{ext}.
func (s *Service) Upload(ctx context.Context, userID, filename string, r io.Reader, contentType string, isPublic bool) (*UploadResult, error) {
	ext := filepath.Ext(filename)
	datePrefix := time.Now().Format("2006-01-02")
	objectPath := fmt.Sprintf("%s/%s/%s%s", userID, datePrefix, uuid.New().String(), ext)

	bucketName := s.uploadsBucket
	if isPublic {
		bucketName = s.publicBucket
	}

	obj := s.client.Bucket(bucketName).Object(objectPath)
	wc := obj.NewWriter(ctx)
	wc.ContentType = contentType
	wc.Metadata = map[string]string{
		"uploaded-by":       userID,
		"original-filename": filename,
	}
	if isPublic {
		wc.CacheControl = "public, max-age=86400"
		wc.PredefinedACL = "publicRead"
	} else {
		wc.CacheControl = "private"
	}

	written, err := io.Copy(wc, r)
	if err != nil {
		wc.Close()
		return nil, fmt.Errorf("writing to GCS: %w", err)
	}
	if err := wc.Close(); err != nil {
		return nil, fmt.Errorf("closing GCS writer: %w", err)
	}

	publicURL := ""
	if isPublic {
		if s.cdnBaseURL != "" {
			publicURL = fmt.Sprintf("%s/%s", strings.TrimRight(s.cdnBaseURL, "/"), objectPath)
		} else {
			publicURL = fmt.Sprintf("https://storage.googleapis.com/%s/%s", bucketName, objectPath)
		}
	}

	s.logger.Info("File uploaded to GCS",
		zap.String("bucket", bucketName),
		zap.String("path", objectPath),
		zap.Int64("size", written))

	return &UploadResult{
		ObjectPath:  objectPath,
		Bucket:      bucketName,
		PublicURL:   publicURL,
		Size:        written,
		ContentType: contentType,
	}, nil
}

// SignedReadURL generates a v4 signed URL for private file download.
func (s *Service) SignedReadURL(ctx context.Context, bucket, objectPath string, expires time.Duration) (string, error) {
	opts := &storage.SignedURLOptions{
		Method:  "GET",
		Expires: time.Now().Add(expires),
		Scheme:  storage.SigningSchemeV4,
	}
	url, err := s.client.Bucket(bucket).SignedURL(objectPath, opts)
	if err != nil {
		return "", fmt.Errorf("generating signed read URL: %w", err)
	}
	return url, nil
}

// SignedUploadURL generates a v4 signed URL for direct client-side upload.
// This lets clients upload directly to GCS without routing bytes through the API.
func (s *Service) SignedUploadURL(ctx context.Context, userID, filename, contentType string, expires time.Duration) (string, string, error) {
	ext := filepath.Ext(filename)
	datePrefix := time.Now().Format("2006-01-02")
	objectPath := fmt.Sprintf("%s/%s/%s%s", userID, datePrefix, uuid.New().String(), ext)

	opts := &storage.SignedURLOptions{
		Method:      "PUT",
		Expires:     time.Now().Add(expires),
		ContentType: contentType,
		Scheme:      storage.SigningSchemeV4,
	}

	url, err := s.client.Bucket(s.uploadsBucket).SignedURL(objectPath, opts)
	if err != nil {
		return "", "", fmt.Errorf("generating signed upload URL: %w", err)
	}

	return url, objectPath, nil
}

// Delete removes an object from Cloud Storage.
func (s *Service) Delete(ctx context.Context, bucket, objectPath string) error {
	if err := s.client.Bucket(bucket).Object(objectPath).Delete(ctx); err != nil {
		if err == storage.ErrObjectNotExist {
			return nil
		}
		return fmt.Errorf("deleting GCS object: %w", err)
	}
	return nil
}

// Copy copies an object within or between buckets.
func (s *Service) Copy(ctx context.Context, srcBucket, srcPath, dstBucket, dstPath string) error {
	src := s.client.Bucket(srcBucket).Object(srcPath)
	dst := s.client.Bucket(dstBucket).Object(dstPath)
	_, err := dst.CopierFrom(src).Run(ctx)
	return err
}

// ReadBytes downloads an object into memory (use for small files only).
func (s *Service) ReadBytes(ctx context.Context, bucket, objectPath string) ([]byte, error) {
	rc, err := s.client.Bucket(bucket).Object(objectPath).NewReader(ctx)
	if err != nil {
		return nil, fmt.Errorf("opening GCS reader: %w", err)
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

// Close shuts down the Storage client.
func (s *Service) Close() {
	if s.client != nil {
		s.client.Close()
	}
}
