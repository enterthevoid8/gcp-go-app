package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/your-org/gcp-go-platform/internal/config"
	"github.com/your-org/gcp-go-platform/internal/database"
	"github.com/your-org/gcp-go-platform/internal/middleware"
	"github.com/your-org/gcp-go-platform/internal/models"
	"github.com/your-org/gcp-go-platform/internal/observability"
	"github.com/your-org/gcp-go-platform/internal/services/bigquery"
	"github.com/your-org/gcp-go-platform/internal/services/firestore"
	"github.com/your-org/gcp-go-platform/internal/services/kms"
	"github.com/your-org/gcp-go-platform/internal/services/pubsub"
	gcpredis "github.com/your-org/gcp-go-platform/internal/services/redis"
	"github.com/your-org/gcp-go-platform/internal/services/storage"
	"github.com/your-org/gcp-go-platform/internal/services/tasks"
	"github.com/your-org/gcp-go-platform/internal/services/translation"
	"github.com/your-org/gcp-go-platform/internal/services/vision"
)

// ── Health Handler ────────────────────────────────────────────────────────────

type HealthHandler struct {
	db        *database.DB
	redis     *gcpredis.Service
	firestore *firestore.Service
	logger    *zap.Logger
}

func NewHealthHandler(db *database.DB, redis *gcpredis.Service, fs *firestore.Service, logger *zap.Logger) *HealthHandler {
	return &HealthHandler{db: db, redis: redis, firestore: fs, logger: logger}
}

func (h *HealthHandler) Full(w http.ResponseWriter, r *http.Request) {
	checks := map[string]any{}
	healthy := true

	// Cloud SQL check
	start := time.Now()
	if err := h.db.Pool.Ping(r.Context()); err != nil {
		checks["database"] = map[string]any{"status": "error", "error": err.Error()}
		healthy = false
	} else {
		checks["database"] = map[string]any{"status": "ok", "latency_ms": time.Since(start).Milliseconds()}
	}

	// Redis check
	start = time.Now()
	if err := h.redis.Ping(r.Context()); err != nil {
		checks["redis"] = map[string]any{"status": "error", "error": err.Error()}
	} else {
		checks["redis"] = map[string]any{"status": "ok", "latency_ms": time.Since(start).Milliseconds()}
	}

	status := "healthy"
	statusCode := http.StatusOK
	if !healthy {
		status = "unhealthy"
		statusCode = http.StatusServiceUnavailable
	}

	writeJSON(w, statusCode, map[string]any{
		"status":    status,
		"timestamp": time.Now().Format(time.RFC3339),
		"checks":    checks,
	})
}

func (h *HealthHandler) Live(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "alive"})
}

func (h *HealthHandler) Ready(w http.ResponseWriter, r *http.Request) {
	if err := h.db.Pool.Ping(r.Context()); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

// ── Content Handler ───────────────────────────────────────────────────────────

type ContentHandler struct {
	db        *database.DB
	firestore *firestore.Service
	redis     *gcpredis.Service
	pubsub    *pubsub.Service
	tasks     *tasks.Service
	bq        *bigquery.Service
	kms       *kms.Service
	metrics   *observability.Metrics
	logger    *zap.Logger
}

func NewContentHandler(db *database.DB, fs *firestore.Service, redis *gcpredis.Service,
	ps *pubsub.Service, t *tasks.Service, bq *bigquery.Service,
	k *kms.Service, m *observability.Metrics, logger *zap.Logger) *ContentHandler {
	return &ContentHandler{db: db, firestore: fs, redis: redis, pubsub: ps,
		tasks: t, bq: bq, kms: k, metrics: m, logger: logger}
}

func (h *ContentHandler) List(w http.ResponseWriter, r *http.Request) {
	user := middleware.AuthUserFromCtx(r.Context())
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 { page = 1 }
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 100 { limit = 20 }
	status := r.URL.Query().Get("status")
	if status == "" { status = "published" }

	offset := (page - 1) * limit
	cacheKey := fmt.Sprintf("content:list:%s:%s:%d:%d", user.DBUserID, status, page, limit)

	var result map[string]any
	err := h.redis.GetOrSet(r.Context(), cacheKey, &result, 60*time.Second, func() (any, error) {
		rows, err := h.db.Pool.Query(r.Context(),
			`SELECT id, title, status, language, tags, created_at, published_at
			 FROM content WHERE user_id=$1 AND status=$2
			 ORDER BY created_at DESC LIMIT $3 OFFSET $4`,
			user.DBUserID, status, limit, offset)
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		var items []map[string]any
		for rows.Next() {
			var id, title, st, lang string
			var tags []string
			var createdAt time.Time
			var publishedAt *time.Time
			if err := rows.Scan(&id, &title, &st, &lang, &tags, &createdAt, &publishedAt); err != nil {
				continue
			}
			items = append(items, map[string]any{
				"id": id, "title": title, "status": st, "language": lang,
				"tags": tags, "created_at": createdAt, "published_at": publishedAt,
			})
		}

		var total int
		h.db.Pool.QueryRow(r.Context(),
			`SELECT COUNT(*) FROM content WHERE user_id=$1 AND status=$2`,
			user.DBUserID, status).Scan(&total)

		pages := (total + limit - 1) / limit
		return map[string]any{
			"items": items,
			"pagination": map[string]any{
				"page": page, "limit": limit, "total": total, "pages": pages,
			},
		}, nil
	})

	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list content")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": result})
}

func (h *ContentHandler) Create(w http.ResponseWriter, r *http.Request) {
	user := middleware.AuthUserFromCtx(r.Context())

	var req struct {
		Title       string   `json:"title"`
		Body        string   `json:"body"`
		Tags        []string `json:"tags"`
		Language    string   `json:"language"`
		IsEncrypted bool     `json:"is_encrypted"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Title == "" || req.Body == "" {
		writeError(w, http.StatusBadRequest, "title and body are required")
		return
	}
	if req.Language == "" { req.Language = "en" }
	if req.Tags == nil { req.Tags = []string{} }

	bodyToStore := req.Body
	var encryptedBody *string

	// Optionally encrypt with Cloud KMS
	if req.IsEncrypted {
		enc, err := h.kms.Encrypt(r.Context(), req.Body)
		if err != nil {
			h.logger.Error("KMS encryption failed", zap.Error(err))
			writeError(w, http.StatusInternalServerError, "encryption failed")
			return
		}
		encryptedBody = &enc
		bodyToStore = "[ENCRYPTED]"
	}

	var id string
	err := h.db.Pool.QueryRow(r.Context(),
		`INSERT INTO content (user_id,title,body,body_encrypted,tags,language,status,metadata)
		 VALUES ($1,$2,$3,$4,$5,$6,'draft','{}') RETURNING id`,
		user.DBUserID, req.Title, bodyToStore, encryptedBody, req.Tags, req.Language,
	).Scan(&id)
	if err != nil {
		h.logger.Error("failed to create content", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to create content")
		return
	}

	// Non-blocking side effects
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		h.firestore.RecordActivity(ctx, firestore.ActivityEvent{
			UserID: user.DBUserID, Type: "content_created",
			ResourceID: id, ResourceType: "content",
		})
		h.pubsub.PublishContentEvent(ctx, id, user.DBUserID, "created")
		h.tasks.EnqueueContentIndex(ctx, id, user.DBUserID)
		h.redis.InvalidatePattern(ctx, fmt.Sprintf("content:list:%s:*", user.DBUserID))
		h.firestore.IncrementCounter(ctx, "content_total")
		h.metrics.Inc(ctx, observability.MetricContentCreated, nil)
		h.bq.Track(models.AnalyticsEvent{
			EventID: uuid.New().String(), UserID: user.DBUserID,
			EventName: "content_created", EventCategory: "content",
			Properties: fmt.Sprintf(`{"content_id":"%s"}`, id),
			CreatedAt:  time.Now(),
		})
	}()

	h.logger.Info("Content created", zap.String("id", id), zap.String("user", user.UID))
	writeJSON(w, http.StatusCreated, map[string]any{
		"data": map[string]any{"id": id, "title": req.Title, "status": "draft"},
	})
}

func (h *ContentHandler) Get(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	user := middleware.AuthUserFromCtx(r.Context())

	var content map[string]any
	err := h.redis.GetOrSet(r.Context(), "content:"+id, &content, 5*time.Minute, func() (any, error) {
		row := h.db.Pool.QueryRow(r.Context(),
			`SELECT id,user_id,title,body,status,language,tags,created_at FROM content WHERE id=$1`, id)
		var cid, uid, title, body, status, lang string
		var tags []string
		var createdAt time.Time
		if err := row.Scan(&cid, &uid, &title, &body, &status, &lang, &tags, &createdAt); err != nil {
			return nil, fmt.Errorf("not found")
		}
		return map[string]any{
			"id": cid, "user_id": uid, "title": title, "body": body,
			"status": status, "language": lang, "tags": tags, "created_at": createdAt,
		}, nil
	})
	if err != nil {
		writeError(w, http.StatusNotFound, "content not found")
		return
	}
	if content["user_id"] != user.DBUserID {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}

	// Track view in BigQuery (async)
	go h.bq.Track(models.AnalyticsEvent{
		EventID: uuid.New().String(), UserID: user.DBUserID,
		EventName: "content_view", EventCategory: "content",
		Properties: fmt.Sprintf(`{"content_id":"%s"}`, id), CreatedAt: time.Now(),
	})

	writeJSON(w, http.StatusOK, map[string]any{"data": content})
}

func (h *ContentHandler) Update(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	user := middleware.AuthUserFromCtx(r.Context())

	var req map[string]any
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}

	_, err := h.db.Pool.Exec(r.Context(),
		`UPDATE content SET title=COALESCE($1,title), body=COALESCE($2,body),
		 status=COALESCE($3,status), updated_at=NOW()
		 WHERE id=$4 AND user_id=$5`,
		nilIfEmpty(req["title"]), nilIfEmpty(req["body"]),
		nilIfEmpty(req["status"]), id, user.DBUserID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "update failed")
		return
	}

	h.redis.Delete(r.Context(), "content:"+id)
	h.redis.InvalidatePattern(r.Context(), fmt.Sprintf("content:list:%s:*", user.DBUserID))
	go h.pubsub.PublishContentEvent(context.Background(), id, user.DBUserID, "updated")

	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]string{"id": id, "status": "updated"}})
}

func (h *ContentHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	user := middleware.AuthUserFromCtx(r.Context())

	_, err := h.db.Pool.Exec(r.Context(),
		`DELETE FROM content WHERE id=$1 AND user_id=$2`, id, user.DBUserID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "delete failed")
		return
	}

	h.redis.Delete(r.Context(), "content:"+id)
	h.redis.InvalidatePattern(r.Context(), fmt.Sprintf("content:list:%s:*", user.DBUserID))
	go h.pubsub.PublishContentEvent(context.Background(), id, user.DBUserID, "deleted")

	w.WriteHeader(http.StatusNoContent)
}

func (h *ContentHandler) SaveDraft(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	user := middleware.AuthUserFromCtx(r.Context())

	var req struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	json.NewDecoder(r.Body).Decode(&req)

	version, err := h.firestore.SaveDraft(r.Context(), id, user.DBUserID, req.Title, req.Body)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save draft")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data": map[string]any{"content_id": id, "version": version, "saved_at": time.Now()},
	})
}

func (h *ContentHandler) GetDraft(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	draft, err := h.firestore.GetDraft(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "draft not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": draft})
}

// ── Media Handler ─────────────────────────────────────────────────────────────

type MediaHandler struct {
	db        *database.DB
	storage   *storage.Service
	vision    *vision.Service
	tasks     *tasks.Service
	firestore *firestore.Service
	cfg       *config.Config
	metrics   *observability.Metrics
	logger    *zap.Logger
}

func NewMediaHandler(db *database.DB, s *storage.Service, v *vision.Service, t *tasks.Service,
	fs *firestore.Service, cfg *config.Config, m *observability.Metrics, logger *zap.Logger) *MediaHandler {
	return &MediaHandler{db: db, storage: s, vision: v, tasks: t, firestore: fs, cfg: cfg, metrics: m, logger: logger}
}

func (h *MediaHandler) Upload(w http.ResponseWriter, r *http.Request) {
	user := middleware.AuthUserFromCtx(r.Context())
	r.Body = http.MaxBytesReader(w, r.Body, 50<<20) // 50MB

	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "failed to parse form")
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "no file provided")
		return
	}
	defer file.Close()

	contentType := header.Header.Get("Content-Type")
	allowed := map[string]bool{
		"image/jpeg": true, "image/png": true, "image/webp": true,
		"image/gif": true, "video/mp4": true, "application/pdf": true,
	}
	if !allowed[contentType] {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported file type")
		return
	}

	// Read into buffer for Vision analysis + upload
	data, err := io.ReadAll(file)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read file")
		return
	}

	// Run Vision safety check for images
	var visionLabels any = []string{}
	isSafe := true

	if contentType[:5] == "image" {
		vResult, err := h.vision.AnalyzeBytes(r.Context(), data)
		if err != nil {
			h.logger.Warn("Vision analysis failed", zap.Error(err))
		} else {
			isSafe = vResult.IsSafe
			visionLabels = vResult.Labels
			if !isSafe {
				writeError(w, http.StatusUnprocessableEntity, "image failed content safety check")
				return
			}
		}
	}

	// Upload to Cloud Storage
	result, err := h.storage.Upload(r.Context(), user.DBUserID,
		header.Filename, bytes.NewReader(data), contentType, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "upload failed")
		return
	}

	labelsJSON, _ := json.Marshal(visionLabels)
	var id string
	err = h.db.Pool.QueryRow(r.Context(),
		`INSERT INTO media_assets (user_id,filename,original_filename,gcs_path,file_size,mime_type,vision_labels,is_safe,status)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'processing') RETURNING id`,
		user.DBUserID, header.Filename, header.Filename, result.ObjectPath,
		result.Size, contentType, string(labelsJSON), isSafe,
	).Scan(&id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "database insert failed")
		return
	}

	// Enqueue async processing
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		h.tasks.EnqueueMediaProcessing(ctx, id, user.DBUserID, result.ObjectPath, contentType)
		h.firestore.RecordActivity(ctx, firestore.ActivityEvent{
			UserID: user.DBUserID, Type: "media_uploaded", ResourceID: id,
		})
		h.metrics.Inc(ctx, observability.MetricMediaUploads,
			map[string]string{"type": contentType})
	}()

	h.logger.Info("Media uploaded", zap.String("id", id), zap.String("path", result.ObjectPath))
	writeJSON(w, http.StatusCreated, map[string]any{
		"data": map[string]any{"id": id, "filename": header.Filename,
			"size": result.Size, "status": "processing"},
	})
}

func (h *MediaHandler) GetDownloadURL(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	user := middleware.AuthUserFromCtx(r.Context())

	var gcsPath string
	err := h.db.Pool.QueryRow(r.Context(),
		`SELECT gcs_path FROM media_assets WHERE id=$1 AND user_id=$2`, id, user.DBUserID).Scan(&gcsPath)
	if err != nil {
		writeError(w, http.StatusNotFound, "media not found")
		return
	}

	url, err := h.storage.SignedReadURL(r.Context(), h.cfg.Storage.UploadsBucket, gcsPath, 60*time.Minute)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to generate URL")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"url": url, "expires_in_minutes": 60}})
}

func (h *MediaHandler) GetUploadURL(w http.ResponseWriter, r *http.Request) {
	user := middleware.AuthUserFromCtx(r.Context())
	var req struct {
		Filename    string `json:"filename"`
		ContentType string `json:"content_type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	url, objectPath, err := h.storage.SignedUploadURL(r.Context(), user.DBUserID, req.Filename, req.ContentType, 15*time.Minute)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to generate upload URL")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{
		"upload_url": url, "object_path": objectPath, "expires_in_minutes": 15,
	}})
}

func (h *MediaHandler) List(w http.ResponseWriter, r *http.Request) {
	user := middleware.AuthUserFromCtx(r.Context())
	rows, err := h.db.Pool.Query(r.Context(),
		`SELECT id, original_filename, mime_type, file_size, status, created_at
		 FROM media_assets WHERE user_id=$1 ORDER BY created_at DESC LIMIT 50`,
		user.DBUserID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		return
	}
	defer rows.Close()

	var items []map[string]any
	for rows.Next() {
		var id, name, mime, status string
		var size int64
		var createdAt time.Time
		rows.Scan(&id, &name, &mime, &size, &status, &createdAt)
		items = append(items, map[string]any{
			"id": id, "filename": name, "mime_type": mime,
			"size": size, "status": status, "created_at": createdAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": items})
}

func (h *MediaHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	user := middleware.AuthUserFromCtx(r.Context())

	var gcsPath string
	err := h.db.Pool.QueryRow(r.Context(),
		`DELETE FROM media_assets WHERE id=$1 AND user_id=$2 RETURNING gcs_path`, id, user.DBUserID).Scan(&gcsPath)
	if err != nil {
		writeError(w, http.StatusNotFound, "media not found")
		return
	}
	go h.storage.Delete(context.Background(), h.cfg.Storage.UploadsBucket, gcsPath)
	w.WriteHeader(http.StatusNoContent)
}

// ── Analytics Handler ─────────────────────────────────────────────────────────

type AnalyticsHandler struct {
	bq     *bigquery.Service
	redis  *gcpredis.Service
	cfg    *config.Config
	logger *zap.Logger
}

func NewAnalyticsHandler(bq *bigquery.Service, redis *gcpredis.Service, cfg *config.Config, logger *zap.Logger) *AnalyticsHandler {
	return &AnalyticsHandler{bq: bq, redis: redis, cfg: cfg, logger: logger}
}

func (h *AnalyticsHandler) Track(w http.ResponseWriter, r *http.Request) {
	user := middleware.AuthUserFromCtx(r.Context())
	var req struct {
		Event      string         `json:"event"`
		Category   string         `json:"category"`
		Properties map[string]any `json:"properties"`
		SessionID  string         `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}

	propsJSON, _ := json.Marshal(req.Properties)
	h.bq.Track(models.AnalyticsEvent{
		EventID:       uuid.New().String(),
		UserID:        user.DBUserID,
		SessionID:     req.SessionID,
		EventName:     req.Event,
		EventCategory: req.Category,
		Properties:    string(propsJSON),
		PageURL:       r.Referer(),
		UserAgent:     r.UserAgent(),
		IPAddress:     r.RemoteAddr,
		CreatedAt:     time.Now(),
	})
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

func (h *AnalyticsHandler) ContentMetrics(w http.ResponseWriter, r *http.Request) {
	contentID := chi.URLParam(r, "contentId")
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days < 1 { days = 30 }

	var metrics map[string]any
	err := h.redis.GetOrSet(r.Context(),
		fmt.Sprintf("analytics:content:%s:%dd", contentID, days),
		&metrics, 5*time.Minute,
		func() (any, error) {
			return h.bq.ContentMetrics(r.Context(), contentID, days)
		})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to fetch metrics")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": metrics})
}

func (h *AnalyticsHandler) Dashboard(w http.ResponseWriter, r *http.Request) {
	// Admin check done via RequireRole middleware (called from router)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "message": "dashboard coming soon"})
}

// ── Translate Handler ─────────────────────────────────────────────────────────

type TranslateHandler struct {
	svc    *translation.Service
	redis  *gcpredis.Service
	db     *database.DB
	logger *zap.Logger
}

func NewTranslateHandler(svc *translation.Service, redis *gcpredis.Service, db *database.DB, logger *zap.Logger) *TranslateHandler {
	return &TranslateHandler{svc: svc, redis: redis, db: db, logger: logger}
}

func (h *TranslateHandler) Text(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text           string `json:"text"`
		TargetLanguage string `json:"target_language"`
		SourceLanguage string `json:"source_language"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Text == "" || req.TargetLanguage == "" {
		writeError(w, http.StatusBadRequest, "text and target_language are required")
		return
	}

	result, err := h.svc.Translate(r.Context(), req.Text, req.TargetLanguage, req.SourceLanguage)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "translation failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": result})
}

func (h *TranslateHandler) Batch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Texts          []string `json:"texts"`
		TargetLanguage string   `json:"target_language"`
		SourceLanguage string   `json:"source_language"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	results, err := h.svc.BatchTranslate(r.Context(), req.Texts, req.TargetLanguage, req.SourceLanguage)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "batch translation failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": results})
}

func (h *TranslateHandler) DetectLanguage(w http.ResponseWriter, r *http.Request) {
	var req struct{ Text string `json:"text"` }
	json.NewDecoder(r.Body).Decode(&req)
	results, err := h.svc.DetectLanguage(r.Context(), req.Text)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "detection failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": results})
}

func (h *TranslateHandler) Languages(w http.ResponseWriter, r *http.Request) {
	display := r.URL.Query().Get("display")
	if display == "" { display = "en" }

	var langs any
	h.redis.GetOrSet(r.Context(), "translate:languages:"+display, &langs, 24*time.Hour, func() (any, error) {
		return h.svc.SupportedLanguages(r.Context(), display)
	})
	writeJSON(w, http.StatusOK, map[string]any{"data": langs})
}

func (h *TranslateHandler) TranslateContent(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req struct{ TargetLanguage string `json:"target_language"` }
	json.NewDecoder(r.Body).Decode(&req)

	var title, body, lang string
	err := h.db.Pool.QueryRow(r.Context(),
		`SELECT title, body, language FROM content WHERE id=$1`, id).Scan(&title, &body, &lang)
	if err != nil {
		writeError(w, http.StatusNotFound, "content not found")
		return
	}

	var result any
	h.redis.GetOrSet(r.Context(),
		fmt.Sprintf("translated:%s:%s", id, req.TargetLanguage),
		&result, time.Hour,
		func() (any, error) {
			results, err := h.svc.BatchTranslate(r.Context(), []string{title, body}, req.TargetLanguage, lang)
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"content_id": id, "target_language": req.TargetLanguage,
				"title": results[0].TranslatedText, "body": results[1].TranslatedText,
				"detected_language": results[0].DetectedLanguage,
			}, nil
		})
	writeJSON(w, http.StatusOK, map[string]any{"data": result})
}

// ── Internal Handler ──────────────────────────────────────────────────────────

type InternalHandler struct {
	db      *database.DB
	vision  *vision.Service
	storage *storage.Service
	cfg     *config.Config
	logger  *zap.Logger
}

func NewInternalHandler(db *database.DB, v *vision.Service, s *storage.Service, cfg *config.Config, logger *zap.Logger) *InternalHandler {
	return &InternalHandler{db: db, vision: v, storage: s, cfg: cfg, logger: logger}
}

func (h *InternalHandler) TaskWorker(w http.ResponseWriter, r *http.Request) {
	retryCount, _ := strconv.Atoi(r.Header.Get("X-CloudTasks-TaskRetryCount"))
	taskName := r.Header.Get("X-CloudTasks-TaskName")

	var payload models.TaskPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		h.logger.Error("Invalid task payload", zap.Error(err))
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	h.logger.Info("Processing task",
		zap.String("type", payload.Type),
		zap.String("task", taskName),
		zap.Int("retry", retryCount))

	if err := h.processTask(r.Context(), payload); err != nil {
		h.logger.Error("Task failed", zap.Error(err), zap.Int("retry", retryCount))
		if retryCount >= 4 {
			w.WriteHeader(http.StatusOK) // Give up after 5 attempts
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "processed"})
}

func (h *InternalHandler) processTask(ctx context.Context, payload models.TaskPayload) error {
	switch payload.Type {
	case "process_media":
		mediaID, _ := payload.Data["media_id"].(string)
		gcsPath, _ := payload.Data["gcs_path"].(string)
		mimeType, _ := payload.Data["mime_type"].(string)

		if len(mimeType) >= 5 && mimeType[:5] == "image" {
			gcsURI := fmt.Sprintf("gs://%s/%s", h.cfg.Storage.UploadsBucket, gcsPath)
			result, err := h.vision.AnalyzeGCS(ctx, gcsURI)
			if err != nil {
				return err
			}
			labelsJSON, _ := json.Marshal(result.Labels)
			status := "ready"
			if !result.IsSafe { status = "rejected" }
			_, err = h.db.Pool.Exec(ctx,
				`UPDATE media_assets SET vision_labels=$1, is_safe=$2, status=$3 WHERE id=$4`,
				string(labelsJSON), result.IsSafe, status, mediaID)
			return err
		}
		_, err := h.db.Pool.Exec(ctx, `UPDATE media_assets SET status='ready' WHERE id=$1`, mediaID)
		return err

	case "index_content":
		contentID, _ := payload.Data["content_id"].(string)
		h.logger.Info("Content indexed", zap.String("id", contentID))
		return nil

	default:
		h.logger.Warn("Unknown task type", zap.String("type", payload.Type))
		return nil
	}
}

func (h *InternalHandler) SchedulerJob(w http.ResponseWriter, r *http.Request) {
	job := chi.URLParam(r, "job")
	h.logger.Info("Scheduler job triggered", zap.String("job", job))
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "job": job})
}

func (h *InternalHandler) PubSubPush(w http.ResponseWriter, r *http.Request) {
	var msg struct {
		Message struct {
			Data      string            `json:"data"`
			MessageID string            `json:"messageId"`
			Attrs     map[string]string `json:"attributes"`
		} `json:"message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	h.logger.Info("Pub/Sub push received", zap.String("messageId", msg.Message.MessageID))
	w.WriteHeader(http.StatusOK) // Ack
}

// ── Shared helpers ────────────────────────────────────────────────────────────

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func nilIfEmpty(v any) any {
	if v == nil { return nil }
	if s, ok := v.(string); ok && s == "" { return nil }
	return v
}
