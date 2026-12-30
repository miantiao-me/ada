package ada

import (
	"context"
	"time"
)

const (
	maxContextOverflows = 2
	maxEmptyRetries     = 1
	maxRetryAfter       = 5 * time.Minute
)

func canRetry(ctx context.Context, used, limit int) bool {
	return ctx.Err() == nil && used < limit
}

func retryBackoff(attempt int, after, jitter time.Duration) time.Duration {
	delay := min(time.Second<<(attempt-1), time.Minute)
	if after > 0 {
		delay = after
	} else {
		jitter = -jitter
	}
	return delay + (delay/time.Millisecond*jitter/100)*time.Millisecond
}
