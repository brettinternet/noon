package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Allow the existing 10s body-read timeout, a full 60s get_run wait,
// and time to encode and write the response.
const apiWriteTimeout = 75 * time.Second

type listenerConfig struct {
	authLimiter *AuthLimiter
}

// ListenerOption configures optional listener behavior.
type ListenerOption func(*listenerConfig)

// WithAuthLimiter shares a per-peer authentication failure limiter across
// listener surfaces (/login, /v1/, and /mcp).
func WithAuthLimiter(limiter *AuthLimiter) ListenerOption {
	return func(cfg *listenerConfig) {
		cfg.authLimiter = limiter
	}
}

// NewListenerHandler mounts the existing webhook/health handler, the
// authenticated JSON API and stateless MCP transport when a token is
// configured, and the web viewer when web is non-nil. The viewer owns every
// path the others don't and authenticates itself.
func NewListenerHandler(webhooks, api, mcp, web http.Handler, token []byte, options ...ListenerOption) http.Handler {
	var cfg listenerConfig
	for _, option := range options {
		if option != nil {
			option(&cfg)
		}
	}
	mux := http.NewServeMux()
	mux.Handle("/healthz", webhooks)
	mux.Handle("/hooks/", webhooks)
	if len(token) > 0 {
		mux.Handle("/v1/", extendWriteDeadline(api))
		mux.Handle("/mcp", extendWriteDeadline(mcp))
	}
	if web != nil {
		mux.Handle("/", web)
	} else {
		mux.Handle("/", webhooks)
	}
	if len(token) == 0 {
		return mux
	}
	if cfg.authLimiter == nil {
		cfg.authLimiter = NewAuthLimiter(AuthLimiterOptions{})
	}
	digest := sha256.Sum256(token)
	return authenticate(digest, cfg.authLimiter, mux)
}

func authenticate(tokenDigest [sha256.Size]byte, limiter *AuthLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requiresBearer(r.URL.Path) {
			if allowed, retryAfter := limiter.Allow(r.RemoteAddr); !allowed {
				if shouldLog, suppressed := limiter.NoteBlocked(r.RemoteAddr); shouldLog {
					logAuthFailure(limiter, "api auth rate-limited", r.RemoteAddr, suppressed)
				}
				w.Header().Set("Retry-After", strconv.Itoa(RetryAfterSeconds(retryAfter)))
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if !hasBearerToken(r, tokenDigest) {
				if shouldLog, suppressed := limiter.RecordFailure(r.RemoteAddr); shouldLog {
					logAuthFailure(limiter, "api auth failed", r.RemoteAddr, suppressed)
				}
				w.Header().Set("WWW-Authenticate", "Bearer")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			limiter.RecordSuccess(r.RemoteAddr)
		}
		next.ServeHTTP(w, r)
	})
}

func logAuthFailure(limiter *AuthLimiter, prefix, remoteAddr string, suppressed int) {
	if suppressed > 0 {
		limiter.Logf("%s remote=%s suppressed=%d", prefix, remoteAddr, suppressed)
		return
	}
	limiter.Logf("%s remote=%s", prefix, remoteAddr)
}

func requiresBearer(path string) bool {
	return path == "/v1" || strings.HasPrefix(path, "/v1/") || path == "/mcp" || strings.HasPrefix(path, "/mcp/")
}

func hasBearerToken(r *http.Request, expected [sha256.Size]byte) bool {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return false
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || scheme != "Bearer" || token == "" || strings.ContainsAny(token, " \t\r\n") {
		return false
	}
	actual := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(expected[:], actual[:]) == 1
}

func extendWriteDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(apiWriteTimeout))
		next.ServeHTTP(w, r)
	})
}
