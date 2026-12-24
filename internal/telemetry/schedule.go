package telemetry

import (
	"time"

	"github.com/discohaus/discopanel/pkg/hub"
)

// Heartbeat timing and retry constants
const (
	// Initial delay after startup before first heartbeat
	FirstDelay = time.Minute
	// Default interval when hub omits next_in_seconds
	DefaultInterval = time.Hour
	// Min and max bounds for hub-requested intervals
	MinInterval = time.Minute
	MaxInterval = 24 * time.Hour
	// Exponential backoff bounds after failed heartbeats
	BackoffStart = time.Minute
	BackoffCap   = time.Hour
	// Wait duration when hub reports telemetry paused
	PausedDelay = time.Hour
	// Timeout for collecting facts and sending one heartbeat
	beatTimeout = 30 * time.Second
	// Minimum interval between repeated failure warning logs
	warnEvery = 10 * time.Minute
)

// Computes clamped delay until next heartbeat from hub response
func NextDelay(resp *hub.HeartbeatResponse) time.Duration {
	if resp == nil || resp.NextInSeconds <= 0 {
		return DefaultInterval
	}
	d := time.Duration(resp.NextInSeconds) * time.Second
	return min(max(d, MinInterval), MaxInterval)
}

// Returns capped exponential backoff for consecutive failures
func Backoff(failures int) time.Duration {
	if failures < 1 {
		failures = 1
	}
	d := BackoffStart
	for i := 1; i < failures && d < BackoffCap; i++ {
		d *= 2
	}
	return min(d, BackoffCap)
}

// Computes retry delay honoring hub pause and Retry-After headers
func RetryDelay(failures int, err error) time.Duration {
	if he := hub.AsError(err); he != nil {
		if he.Paused() {
			return PausedDelay
		}
		if he.RateLimited() && he.RetryAfter > 0 {
			return min(max(he.RetryAfter, Backoff(failures)), BackoffCap)
		}
	}
	return Backoff(failures)
}
