package httpapi

import (
	"fmt"
	"testing"
	"time"
)

func TestAuthLimiterWindowEvictionAndLogThrottling(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	limiter := NewAuthLimiter(AuthLimiterOptions{
		MaxFailures: 3,
		Window:      time.Minute,
		MaxPeers:    4,
		LogInterval: time.Minute,
		Now:         func() time.Time { return now },
	})

	// Three failures hit the limit; only the first emits a log line.
	for i := 0; i < 3; i++ {
		if ok, _ := limiter.Allow("192.0.2.1:1000"); !ok {
			t.Fatalf("attempt %d unexpectedly blocked", i+1)
		}
		shouldLog, suppressed := limiter.RecordFailure(fmt.Sprintf("192.0.2.1:%d", 1000+i))
		if i == 0 && (!shouldLog || suppressed != 0) {
			t.Fatalf("first failure: shouldLog=%v suppressed=%d, want true 0", shouldLog, suppressed)
		}
		if i > 0 && shouldLog {
			t.Fatalf("failure %d should be throttled", i+1)
		}
	}

	// Fourth attempt is blocked with Retry-After, while another IP is unaffected.
	if ok, retry := limiter.Allow("192.0.2.1:9999"); ok || RetryAfterSeconds(retry) != 60 {
		t.Fatalf("blocked peer: ok=%v retry=%v", ok, retry)
	}
	if ok, _ := limiter.Allow("192.0.2.2:1000"); !ok {
		t.Fatal("other IP unexpectedly blocked")
	}
	if shouldLog, _ := limiter.NoteBlocked("192.0.2.1:9999"); shouldLog {
		t.Fatal("blocked attempt within log interval should be throttled")
	}

	// Advancing past the window recovers the peer and emits a throttled summary on the next failure.
	now = now.Add(time.Minute)
	if ok, _ := limiter.Allow("192.0.2.1:1000"); !ok {
		t.Fatal("peer did not recover after window elapsed")
	}
	shouldLog, suppressed := limiter.RecordFailure("192.0.2.1:1000")
	if !shouldLog || suppressed != 3 {
		t.Fatalf("post-interval failure: shouldLog=%v suppressed=%d, want true 3", shouldLog, suppressed)
	}

	// Successful auth clears tracked state for the peer.
	limiter.RecordSuccess("192.0.2.1:2000")
	if limiter.Len() != 0 {
		t.Fatalf("len after RecordSuccess = %d, want 0", limiter.Len())
	}

	// Random-IP flood stays bounded by MaxPeers.
	for i := 0; i < 20; i++ {
		now = now.Add(time.Second)
		limiter.RecordFailure(fmt.Sprintf("198.51.100.%d:5000", i+1))
		if limiter.Len() > 4 {
			t.Fatalf("tracked peers = %d, exceeded MaxPeers=4", limiter.Len())
		}
	}
}
