package middleware

import (
	"log/slog"
	"net/http"
	"time"
)

func LoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		rec := newStatusRecorder(w)

		// ReverseProxy aborts interrupted streams by panicking with http.ErrAbortHandler.
		// Leave that signal intact for net/http and retain the bytes already sent.
		completed := false
		defer func() {
			if r.URL.Path != "/health" {
				logAccess(r, rec.status, rec.bytes, time.Since(start), completed)
			}
		}()
		next.ServeHTTP(rec, r)
		completed = true
	})
}

func logAccess(r *http.Request, status int, bytes int, duration time.Duration, completed bool) {
	slog.Info(
		"access",
		"method", r.Method,
		"host", r.Host,
		"path", r.URL.Path,
		"status", status,
		"bytes", bytes,
		"completed", completed,
		"duration_ms", duration.Milliseconds(),
		"remote_addr", r.RemoteAddr,
		"request_id", RequestIDFromContext(r.Context()),
	)
}
