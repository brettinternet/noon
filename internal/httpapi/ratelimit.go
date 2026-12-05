package httpapi

import (
	"math"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	defaultAuthMaxFailures = 10
	defaultAuthWindow      = time.Minute
	defaultAuthMaxPeers    = 4096
	defaultAuthLogInterval = time.Minute
)

// AuthLimiterOptions configures per-peer authentication failure rate limiting
// and throttled failure logging. Zero values use safe defaults.
type AuthLimiterOptions struct {
	MaxFailures int
	Window      time.Duration
	MaxPeers    int
	LogInterval time.Duration
	Now         func() time.Time
	Logf        func(format string, args ...any)
}

type authPeer struct {
	failures       int
	windowStart    time.Time
	lastSeen       time.Time
	lastLogged     time.Time
	suppressedLogs int
}

// AuthLimiter bounds failed authentication attempts per peer IP and throttles
// failure log output across /login, /v1/, and /mcp.
type AuthLimiter struct {
	mu          sync.Mutex
	maxFailures int
	window      time.Duration
	maxPeers    int
	logInterval time.Duration
	now         func() time.Time
	logf        func(format string, args ...any)
	entries     map[string]*authPeer
}

// NewAuthLimiter builds a bounded in-memory per-IP auth failure limiter.
func NewAuthLimiter(options AuthLimiterOptions) *AuthLimiter {
	if options.MaxFailures <= 0 {
		options.MaxFailures = defaultAuthMaxFailures
	}
	if options.Window <= 0 {
		options.Window = defaultAuthWindow
	}
	if options.MaxPeers <= 0 {
		options.MaxPeers = defaultAuthMaxPeers
	}
	if options.LogInterval <= 0 {
		options.LogInterval = defaultAuthLogInterval
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	return &AuthLimiter{
		maxFailures: options.MaxFailures,
		window:      options.Window,
		maxPeers:    options.MaxPeers,
		logInterval: options.LogInterval,
		now:         options.Now,
		logf:        options.Logf,
		entries:     make(map[string]*authPeer),
	}
}

// ClientKey extracts the peer IP from r.RemoteAddr without trusting spoofable
// forwarding headers.
func ClientKey(remoteAddr string) string {
	trimmed := strings.TrimSpace(remoteAddr)
	host, _, err := net.SplitHostPort(trimmed)
	if err != nil {
		return trimmed
	}
	return host
}

// RetryAfterSeconds rounds a remaining block duration up to whole seconds (at least 1).
func RetryAfterSeconds(d time.Duration) int {
	seconds := int(math.Ceil(d.Seconds()))
	if seconds < 1 {
		return 1
	}
	return seconds
}

// Allow reports whether the peer may attempt authentication. When blocked, it
// returns the remaining duration until the failure window elapses.
func (l *AuthLimiter) Allow(remoteAddr string) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	key := ClientKey(remoteAddr)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	entry, ok := l.entries[key]
	if !ok {
		return true, 0
	}
	windowEnd := entry.windowStart.Add(l.window)
	if !now.Before(windowEnd) {
		entry.failures = 0
		entry.windowStart = now
		return true, 0
	}
	if entry.failures >= l.maxFailures {
		return false, windowEnd.Sub(now)
	}
	return true, 0
}

// RecordFailure records a failed authentication attempt for the peer and
// reports whether the caller should emit a log line along with the count of
// suppressed failures since the previous log line.
func (l *AuthLimiter) RecordFailure(remoteAddr string) (shouldLog bool, suppressed int) {
	if l == nil {
		return true, 0
	}
	key := ClientKey(remoteAddr)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	entry := l.entryLocked(key, now)
	if !now.Before(entry.windowStart.Add(l.window)) {
		entry.failures = 0
		entry.windowStart = now
	}
	entry.failures++
	entry.lastSeen = now
	return l.checkLogLocked(entry, now)
}

// NoteBlocked accounts for a request rejected with 429 without extending the
// active rate-limit window, returning throttled log guidance.
func (l *AuthLimiter) NoteBlocked(remoteAddr string) (shouldLog bool, suppressed int) {
	if l == nil {
		return false, 0
	}
	key := ClientKey(remoteAddr)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	entry, ok := l.entries[key]
	if !ok {
		return false, 0
	}
	entry.lastSeen = now
	return l.checkLogLocked(entry, now)
}

// RecordSuccess clears any tracked failure state for the peer.
func (l *AuthLimiter) RecordSuccess(remoteAddr string) {
	if l == nil {
		return
	}
	key := ClientKey(remoteAddr)
	l.mu.Lock()
	delete(l.entries, key)
	l.mu.Unlock()
}

// Logf emits a formatted message through the limiter's configured logger, if any.
func (l *AuthLimiter) Logf(format string, args ...any) {
	if l != nil && l.logf != nil {
		l.logf(format, args...)
	}
}

// Len returns the number of currently tracked peer entries.
func (l *AuthLimiter) Len() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.entries)
}

func (l *AuthLimiter) entryLocked(key string, now time.Time) *authPeer {
	if entry, ok := l.entries[key]; ok {
		return entry
	}
	if len(l.entries) >= l.maxPeers {
		l.evictLocked(now)
	}
	entry := &authPeer{windowStart: now, lastSeen: now}
	l.entries[key] = entry
	return entry
}

func (l *AuthLimiter) evictLocked(now time.Time) {
	for k, entry := range l.entries {
		if !now.Before(entry.windowStart.Add(l.window)) && (entry.lastLogged.IsZero() || !now.Before(entry.lastLogged.Add(l.logInterval))) {
			delete(l.entries, k)
		}
	}
	if len(l.entries) < l.maxPeers {
		return
	}
	var oldestKey string
	var oldestTime time.Time
	first := true
	for k, entry := range l.entries {
		if first || entry.lastSeen.Before(oldestTime) {
			oldestKey = k
			oldestTime = entry.lastSeen
			first = false
		}
	}
	if !first {
		delete(l.entries, oldestKey)
	}
}

func (l *AuthLimiter) checkLogLocked(entry *authPeer, now time.Time) (bool, int) {
	if entry.lastLogged.IsZero() || !now.Before(entry.lastLogged.Add(l.logInterval)) {
		suppressed := entry.suppressedLogs
		entry.suppressedLogs = 0
		entry.lastLogged = now
		return true, suppressed
	}
	entry.suppressedLogs++
	return false, 0
}
