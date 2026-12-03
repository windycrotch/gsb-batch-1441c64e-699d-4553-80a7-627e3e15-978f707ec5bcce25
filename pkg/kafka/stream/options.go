package stream

import (
	"math"
	"time"
)

// Clock isolates time-based behaviour so retry backoff can be driven
// deterministically in tests.
type Clock interface {
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

type consumerConfig struct {
	startOffset int64
	// retryBackoff maps the current (1-based) attempt number to the wait time
	// before the next attempt.
	retryBackoff func(attempt int) time.Duration
	clock        Clock
}

// Option customises the partition consumer.
type Option func(*consumerConfig)

// WithStartOffset chooses where consumption begins when no committed offset
// exists yet. Defaults to the oldest offset so nothing is missed after a first
// deployment or an offset reset.
func WithStartOffset(offset int64) Option {
	return func(c *consumerConfig) { c.startOffset = offset }
}

// WithRetryBackoff overrides the exponential backoff schedule, mainly useful
// in tests.
func WithRetryBackoff(fn func(attempt int) time.Duration) Option {
	return func(c *consumerConfig) { c.retryBackoff = fn }
}

// WithClock injects a test clock.
func WithClock(clock Clock) Option {
	return func(c *consumerConfig) { c.clock = clock }
}

const (
	baseRetryDelay = 200 * time.Millisecond
	maxRetryDelay  = 30 * time.Second
)

func defaultConfig() *consumerConfig {
	return &consumerConfig{
		startOffset: StartOffsetOldest,
		retryBackoff: func(attempt int) time.Duration {
			if attempt < 1 {
				attempt = 1
			}
			// 0.2s, 0.4s, 0.8s, ... capped at 30s.
			exp := float64(baseRetryDelay) * math.Pow(2, float64(attempt-1))
			if exp > float64(maxRetryDelay) || math.IsInf(exp, 0) {
				return maxRetryDelay
			}
			return time.Duration(exp)
		},
		clock: realClock{},
	}
}
