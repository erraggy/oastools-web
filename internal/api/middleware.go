package api

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

// RateLimiter implements rate limiting per visitor using token buckets. A
// visitor is an IPv4 address or an IPv6 /64 network (limitKey).
type RateLimiter struct {
	visitors sync.Map
	rate     rate.Limit
	burst    int
	done     chan struct{}
}

type visitorInfo struct {
	limiter  *rate.Limiter
	lastSeen atomic.Int64 // Unix nano timestamp for safe concurrent access
}

// NewRateLimiter creates a rate limiter with the given requests per minute and burst size.
func NewRateLimiter(rpm, burst int) *RateLimiter {
	rl := &RateLimiter{
		rate:  rate.Limit(float64(rpm) / 60.0),
		burst: burst,
		done:  make(chan struct{}),
	}
	go rl.cleanup()
	return rl
}

// Stop terminates the cleanup goroutine. Call during graceful shutdown.
func (rl *RateLimiter) Stop() {
	close(rl.done)
}

func (rl *RateLimiter) getVisitor(ip string) *rate.Limiter {
	now := time.Now().UnixNano()

	// Try to load existing visitor first
	if v, exists := rl.visitors.Load(ip); exists {
		vi, ok := v.(*visitorInfo)
		if !ok {
			slog.Error("unexpected type in rate limiter visitors map",
				"ip", ip,
				"type", fmt.Sprintf("%T", v),
			)
			// Fall through to create new limiter
		} else {
			vi.lastSeen.Store(now)
			return vi.limiter
		}
	}

	// Create new visitor atomically to prevent race condition
	newInfo := &visitorInfo{
		limiter: rate.NewLimiter(rl.rate, rl.burst),
	}
	newInfo.lastSeen.Store(now)

	// LoadOrStore ensures only one limiter is created per IP
	actual, _ := rl.visitors.LoadOrStore(ip, newInfo)
	vi := actual.(*visitorInfo)
	vi.lastSeen.Store(now)
	return vi.limiter
}

func (rl *RateLimiter) cleanup() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-rl.done:
			return
		case <-ticker.C:
			cutoff := time.Now().Add(-3 * time.Minute).UnixNano()
			rl.visitors.Range(func(key, value any) bool {
				vi, ok := value.(*visitorInfo)
				if !ok {
					slog.Error("unexpected type in rate limiter during cleanup",
						"key", key,
						"type", fmt.Sprintf("%T", value),
					)
					rl.visitors.Delete(key) // Clean up bad entry
					return true
				}
				if vi.lastSeen.Load() < cutoff {
					rl.visitors.Delete(key)
				}
				return true
			})
		}
	}
}

// Middleware returns an HTTP middleware that enforces rate limits.
// Static files and health checks are excluded from rate limiting.
func (rl *RateLimiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip rate limiting for static files and health checks
		if strings.HasPrefix(r.URL.Path, "/static/") || r.URL.Path == "/health" {
			next.ServeHTTP(w, r)
			return
		}

		ip := realIP(r)
		limiter := rl.getVisitor(limitKey(ip))

		if !limiter.Allow() {
			slog.Warn("rate limit exceeded", "ip", ip, "path", r.URL.Path)
			w.Header().Set("Retry-After", "60")
			http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// realIP returns the address a request is limited and logged by. Cloud Run
// appends the address it received the request from to X-Forwarded-For, after
// anything the visitor sent, so only the last entry is one a visitor cannot
// choose. This holds while nothing but Cloud Run forwards to the service: a
// load balancer in front would add an entry of its own after the visitor's.
func realIP(r *http.Request) string {
	if lines := r.Header.Values("X-Forwarded-For"); len(lines) > 0 {
		last := lines[len(lines)-1]
		if idx := strings.LastIndex(last, ","); idx != -1 {
			last = last[idx+1:]
		}
		if ip := strings.TrimSpace(last); ip != "" {
			return ip
		}
	}
	// Strip port from RemoteAddr
	if idx := strings.LastIndex(r.RemoteAddr, ":"); idx != -1 {
		return r.RemoteAddr[:idx]
	}
	return r.RemoteAddr
}

// ipv6VisitorBits is how much of an IPv6 address names one visitor. A single
// customer is routinely given a whole /64, so the addresses inside one are
// limited together.
const ipv6VisitorBits = 64

// limitKey returns what the address realIP gave is limited by: an IPv4
// address itself, and the /64 network of an IPv6 address. Text that is no
// address is its own key.
func limitKey(ip string) string {
	text := ip
	if inner, ok := strings.CutPrefix(text, "["); ok {
		if inner, ok = strings.CutSuffix(inner, "]"); ok {
			text = inner
		}
	}
	addr, err := netip.ParseAddr(text)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	return netip.PrefixFrom(addr, ipv6VisitorBits).Masked().String()
}

// Recovery catches panics and returns 500 Internal Server Error.
func Recovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				slog.Error("panic recovered",
					"error", err,
					"stack", string(debug.Stack()),
					"method", r.Method,
					"path", r.URL.Path,
					"ip", realIP(r),
				)
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// Logging logs request details including method, path, status, and duration.
func Logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		wrapped := &responseWriter{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(wrapped, r)

		slog.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", wrapped.status,
			"duration", time.Since(start),
			"ip", realIP(r),
		)
	})
}

type responseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *responseWriter) WriteHeader(status int) {
	if !w.wroteHeader {
		w.status = status
		w.wroteHeader = true
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *responseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap returns the underlying ResponseWriter for http.ResponseController compatibility.
func (w *responseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// RequestSizeLimiter returns middleware that enforces maximum request body size.
func RequestSizeLimiter(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ContentLength > maxBytes {
				slog.Warn("request body too large",
					"content_length", r.ContentLength,
					"max_bytes", maxBytes,
					"ip", realIP(r),
					"path", r.URL.Path,
				)
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			next.ServeHTTP(w, r)
		})
	}
}

// Timeout returns middleware that enforces a request processing timeout.
func Timeout(d time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.TimeoutHandler(next, d, "request timeout")
	}
}

// ConcurrencyLimiter returns middleware that limits concurrent requests globally.
func ConcurrencyLimiter(maxConcurrent int) func(http.Handler) http.Handler {
	sem := make(chan struct{}, maxConcurrent)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
				next.ServeHTTP(w, r)
			default:
				slog.Warn("server busy, rejecting request",
					"max_concurrent", maxConcurrent,
					"ip", realIP(r),
					"path", r.URL.Path,
				)
				http.Error(w, "server busy", http.StatusServiceUnavailable)
			}
		})
	}
}

// SecurityHeaders sets Content-Security-Policy and other security headers.
// CSP restricts script/style sources to known CDNs and emgithub.com.
// 'unsafe-inline' is required for the highlight.js init script in base.html
// and for styles injected by emgithub embeds.
// cdn.jsdelivr.net is needed because emgithub's embed script loads highlight.js
// assets (theme CSS + line-numbers plugin) from there at runtime.
func SecurityHeaders(next http.Handler) http.Handler {
	csp := strings.Join([]string{
		"default-src 'self'",
		"script-src 'self' 'unsafe-inline' https://unpkg.com https://cdnjs.cloudflare.com https://emgithub.com https://cdn.jsdelivr.net",
		"style-src 'self' 'unsafe-inline' https://cdnjs.cloudflare.com https://emgithub.com https://cdn.jsdelivr.net",
		"font-src 'self'",
		"img-src 'self' data:",
		"connect-src 'self' https://raw.githubusercontent.com https://cdn.jsdelivr.net",
		"frame-src 'none'",
		"object-src 'none'",
		"base-uri 'self'",
	}, "; ")

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		next.ServeHTTP(w, r)
	})
}

// StaticCache wraps a handler to add Cache-Control headers for static assets.
// Uses immutable caching since embedded files only change on deployment.
func StaticCache(maxAge time.Duration) func(http.Handler) http.Handler {
	cacheControl := fmt.Sprintf("public, max-age=%d, immutable", int(maxAge.Seconds()))
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", cacheControl)
			next.ServeHTTP(w, r)
		})
	}
}
