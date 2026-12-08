package core

import (
	"context"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/limits"
)

// What the claims unit calls that the messages unit provides and the skeleton had no stub for.
// The messages unit has them (render.go, messages.go); drop this file when it is merged.

// QueryMessages runs sql, a MessageSelect with its where and order by, and renders each row in
// the order the query gives them.
func QueryMessages(ctx context.Context, q db.Querier, sql string, args ...any) ([]api.Message, error) {
	panic("not ported: needed by claims")
}

// rateLimits are the Service's limits; none when it was made without any, as tests do.
func (s *Service) rateLimits() *Limits { panic("not ported: needed by claims") }

// limitHit counts one try against l for key: 429 rate_limited with Retry-After when it is over.
// A nil limiter counts nothing.
func limitHit(l *limits.RateLimiter[int64], key int64) error {
	panic("not ported: needed by claims")
}
