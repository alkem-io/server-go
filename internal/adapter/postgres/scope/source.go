// Package scope owns PostgreSQL sessions and grants only transaction or named query capabilities.
package scope

import (
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type Source struct {
	pool  *pgxpool.Pool
	bound time.Duration
}

func New(pool *pgxpool.Pool) *Source {
	milliseconds, err := strconv.ParseInt(pool.Config().ConnConfig.RuntimeParams["transaction_timeout"], 10, 64)
	var bound time.Duration
	if err == nil && milliseconds > 0 {
		bound = time.Duration(milliseconds) * time.Millisecond
	}
	return &Source{pool: pool, bound: bound}
}

func (s *Source) Same(other *Source) bool         { return other != nil && s.pool == other.pool }
func (s *Source) MaxConns() int32                 { return s.pool.Config().MaxConns }
func (s *Source) TransactionBound() time.Duration { return s.bound }
