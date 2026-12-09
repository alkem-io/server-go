package app

import (
	"context"
	"sync"
	"time"
)

// SQLStats is the request-scoped query collector behind the response
// extension. The pgx tracer (postgres adapter) records into it; the GraphQL
// extension (graphql adapter) reads it. It lives here so the two adapters
// never import each other. No cross-request bleed: one
// instance per request context, never global.
type SQLStats struct {
	mu       sync.Mutex
	queries  int
	controls int
	dbTime   time.Duration
}

func (s *SQLStats) RecordControl(d time.Duration) {
	s.mu.Lock()
	s.controls++
	s.dbTime += d
	s.mu.Unlock()
}

func (s *SQLStats) Controls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.controls
}

func (s *SQLStats) Record(d time.Duration) {
	s.mu.Lock()
	s.queries++
	s.dbTime += d
	s.mu.Unlock()
}

func (s *SQLStats) AddTime(d time.Duration) {
	s.mu.Lock()
	s.dbTime += d
	s.mu.Unlock()
}

func (s *SQLStats) Snapshot() (queries int, dbTime time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.queries, s.dbTime
}

type sqlStatsCtxKey struct{}

func WithSQLStats(ctx context.Context, s *SQLStats) context.Context {
	return context.WithValue(ctx, sqlStatsCtxKey{}, s)
}

// SQLStatsFrom returns the request collector, or nil when stats are off
// (non-dev mode, background work).
func SQLStatsFrom(ctx context.Context) *SQLStats {
	s, _ := ctx.Value(sqlStatsCtxKey{}).(*SQLStats)
	return s
}
