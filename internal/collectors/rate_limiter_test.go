package collectors

import (
	"context"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

// Running out of requests must slow the collector down until the limit resets,
// without stopping it for good.
func TestUpdateRateLimiter_NothingLeft(t *testing.T) {
	for _, remaining := range []int{0, 1} {
		gc := createTestCollector()
		gc.config.GitHub.RateLimitBuffer = 0.8
		gc.limiter = rate.NewLimiter(1000, 1)
		gc.rateLimitRemaining = remaining
		gc.rateLimitReset = time.Now().Add(200 * time.Millisecond)

		gc.updateRateLimiter()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		start := time.Now()

		_ = gc.limiter.Wait(ctx) // the burst

		if err := gc.limiter.Wait(ctx); err != nil {
			t.Errorf("remaining %d: collector is blocked after the reset: %v", remaining, err)
		} else if waited := time.Since(start); waited < 100*time.Millisecond {
			t.Errorf("remaining %d: waited %v, want about 200ms", remaining, waited)
		}

		cancel()
	}
}
