package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/auth"
	"go.uber.org/zap"
	"google.golang.org/api/option"

	"github.com/your-org/gcp-go-platform/internal/config"
	"github.com/your-org/gcp-go-platform/internal/database"
	"github.com/your-org/gcp-go-platform/internal/models"
	"github.com/your-org/gcp-go-platform/internal/observability"
	gcpredis "github.com/your-org/gcp-go-platform/internal/services/redis"
)

type contextKey string

const (
	AuthUserKey contextKey = "auth_user"
)

// AuthUserFromCtx retrieves the authenticated user from the request context.
func AuthUserFromCtx(ctx context.Context) *models.AuthUser {
	if u, ok := ctx.Value(AuthUserKey).(*models.AuthUser); ok {
		return u
	}
	return nil
}

// ── Firebase Auth Middleware ──────────────────────────────────────────────────

var firebaseAuthClient *auth.Client

func initFirebaseAuth(cfg *config.Config) (*auth.Client, error) {
	if firebaseAuthClient != nil {
		return firebaseAuthClient, nil
	}

	var app *firebase.App
	var err error

	// In production, uses Application Default Credentials (Workload Identity)
	app, err = firebase.NewApp(context.Background(), &firebase.Config{
		ProjectID: cfg.Firebase.ProjectID,
	}, option.WithoutAuthentication()) // ADC handles this

	if err != nil {
		return nil, err
	}

	firebaseAuthClient, err = app.Auth(context.Background())
	return firebaseAuthClient, err
}

// FirebaseAuth verifies Firebase JWT tokens on each request.
// Verified tokens are cached in Redis for 5 minutes to reduce verification overhead.
func FirebaseAuth(cfg *config.Config, redis *gcpredis.Service, db *database.DB, logger *zap.Logger) func(http.Handler) http.Handler {
	authClient, err := initFirebaseAuth(cfg)
	if err != nil {
		logger.Fatal("failed to init Firebase Auth", zap.Error(err))
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			header := r.Header.Get("Authorization")
			if !strings.HasPrefix(header, "Bearer ") {
				writeError(w, http.StatusUnauthorized, "missing or invalid authorization header")
				return
			}

			token := header[7:]
			cacheKey := "auth:token:" + token[max(0, len(token)-32):]

			var authUser models.AuthUser
			cacheHit := redis.Get(r.Context(), cacheKey, &authUser) == nil

			if !cacheHit {
				decoded, err := authClient.VerifyIDTokenAndCheckRevoked(r.Context(), token)
				if err != nil {
					if auth.IsIDTokenExpired(err) {
						writeError(w, http.StatusUnauthorized, "token expired")
					} else if auth.IsIDTokenRevoked(err) {
						writeError(w, http.StatusUnauthorized, "token revoked")
					} else {
						logger.Warn("auth verification failed", zap.Error(err), zap.String("ip", r.RemoteAddr))
						writeError(w, http.StatusUnauthorized, "invalid token")
					}
					return
				}

				roles, _ := decoded.Claims["roles"].([]any)
				roleStrings := make([]string, 0, len(roles))
				for _, role := range roles {
					if s, ok := role.(string); ok {
						roleStrings = append(roleStrings, s)
					}
				}
				if admin, _ := decoded.Claims["admin"].(bool); admin {
					roleStrings = append(roleStrings, "admin")
				}

				authUser = models.AuthUser{
					UID:         decoded.UID,
					Email:       decoded.Claims["email"].(string),
					DisplayName: decoded.Claims["name"].(string),
					Roles:       roleStrings,
				}

				// Look up internal DB user ID
				row := db.Pool.QueryRow(r.Context(),
					`SELECT id FROM users WHERE firebase_uid = $1 AND is_active = true`,
					decoded.UID)
				_ = row.Scan(&authUser.DBUserID)

				// Cache for 5 minutes
				_ = redis.Set(r.Context(), cacheKey, authUser, 5*time.Minute)
			}

			ctx := context.WithValue(r.Context(), AuthUserKey, &authUser)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// RequireRole returns a middleware that enforces role-based access control.
func RequireRole(roles ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user := AuthUserFromCtx(r.Context())
			if user == nil {
				writeError(w, http.StatusUnauthorized, "not authenticated")
				return
			}
			for _, required := range roles {
				for _, has := range user.Roles {
					if has == required {
						next.ServeHTTP(w, r)
						return
					}
				}
			}
			writeError(w, http.StatusForbidden, "insufficient permissions")
		})
	}
}

// ── Request Logging ───────────────────────────────────────────────────────────

// RequestLogger logs each HTTP request with timing, status, trace correlation.
func RequestLogger(logger *zap.Logger, cfg *config.Config, metrics *observability.Metrics) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			ww := newResponseWriter(w)

			// Inject trace ID for Cloud Logging correlation
			traceHeader := r.Header.Get("X-Cloud-Trace-Context")
			traceID := observability.TraceFromHeader(traceHeader, cfg.GCP.ProjectID)

			next.ServeHTTP(ww, r)

			duration := time.Since(start)
			statusCode := ww.status

			level := zap.InfoLevel
			if statusCode >= 500 {
				level = zap.ErrorLevel
			} else if statusCode >= 400 {
				level = zap.WarnLevel
			}

			fields := []zap.Field{
				zap.String("method", r.Method),
				zap.String("path", r.URL.Path),
				zap.Int("status", statusCode),
				zap.Duration("duration", duration),
				zap.String("ip", r.RemoteAddr),
				zap.String("user_agent", r.UserAgent()),
				zap.Int64("duration_ms", duration.Milliseconds()),
			}
			if traceID != "" {
				fields = append(fields, zap.String("logging.googleapis.com/trace", traceID))
			}
			if user := AuthUserFromCtx(r.Context()); user != nil {
				fields = append(fields, zap.String("uid", user.UID))
			}

			logger.Log(level, "request", fields...)

			// Cloud Monitoring metrics (async, non-blocking)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				labels := map[string]string{
					"method": r.Method,
					"status": http.StatusText(statusCode),
				}
				metrics.Write(ctx, observability.MetricAPILatency, float64(duration.Milliseconds()), labels)
				metrics.Inc(ctx, observability.MetricAPIRequests, labels)
			}()
		})
	}
}

// ── Security Headers ──────────────────────────────────────────────────────────

func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-XSS-Protection", "1; mode=block")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Permissions-Policy", "geolocation=(), camera=(), microphone=()")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains; preload")
		w.Header().Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data: https://storage.googleapis.com; script-src 'self'")
		next.ServeHTTP(w, r)
	})
}

// ── Internal Auth ─────────────────────────────────────────────────────────────

// InternalAuth validates that requests to /internal/* come from Cloud Tasks or Scheduler.
// In production, Cloud Run validates OIDC tokens at the infrastructure level.
func InternalAuth(cfg *config.Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if cfg.Env == "development" {
				next.ServeHTTP(w, r)
				return
			}
			// In production: Cloud Run validates OIDC token at infrastructure level
			// The token header is present if Cloud Tasks/Scheduler called this endpoint
			if r.Header.Get("Authorization") == "" {
				writeError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg}) //nolint:errcheck
}

type responseWriter struct {
	http.ResponseWriter
	status int
}

func newResponseWriter(w http.ResponseWriter) *responseWriter {
	return &responseWriter{ResponseWriter: w, status: http.StatusOK}
}

func (rw *responseWriter) WriteHeader(status int) {
	rw.status = status
	rw.ResponseWriter.WriteHeader(status)
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
