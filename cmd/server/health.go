package main

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/tabloy/keygate/internal/middleware"
	"github.com/tabloy/keygate/internal/version"
)

// healthPinger is the one capability the health check needs from the
// database: can this process reach it right now? Narrowing it to a
// single method keeps the check testable against a local double and
// keeps the endpoint from reaching for anything else on the store.
type healthPinger interface {
	PingContext(ctx context.Context) error
}

// rateLimitStateProvider reports the shared limiter's state. The
// production implementation wraps middleware.SharedRateLimitState; a
// test can hand in its own.
type rateLimitStateProvider interface {
	SharedRateLimitState() (middleware.RateLimitState, bool)
}

// sharedRateLimiter is the production rateLimitStateProvider: it reads
// whatever backend the limiter installed at startup.
type sharedRateLimiter struct{}

func (sharedRateLimiter) SharedRateLimitState() (middleware.RateLimitState, bool) {
	return middleware.SharedRateLimitState()
}

// healthHandler answers GET /health. The database being unreachable is
// a 503, because a process that cannot read the database cannot serve
// a license request either. The cause is written to the log only: a
// driver error can carry host names, usernames and ports, and this
// endpoint is public. When the database comes back the next request
// answers 200 without any operator action.
//
// The response body names no connection detail, only the status of
// each check.
func healthHandler(db healthPinger, rl rateLimitStateProvider, logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		status := "ok"
		checks := gin.H{}

		if err := db.PingContext(c.Request.Context()); err != nil {
			status = "degraded"
			checks["database"] = "error"
			logger.Error("health check: database unreachable", "error", err)
		} else {
			checks["database"] = "ok"
		}

		if rl != nil {
			state, ok := rl.SharedRateLimitState()
			if ok {
				checks["rate_limit"] = state.Mode
				if state.Degraded {
					// The process is still serving and still limiting, so
					// this alone is not a 503; it is a signal to the
					// operator that the shared counter is not in use.
					logger.Warn("health check: rate limit backend degraded",
						"last_error", state.LastError, "since", state.Since)
				}
			}
		}

		code := http.StatusOK
		if status != "ok" {
			code = http.StatusServiceUnavailable
		}
		c.JSON(code, gin.H{"status": status, "checks": checks, "version": version.Version})
	}
}
