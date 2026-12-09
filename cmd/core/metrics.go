package main

import (
	"context"
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// coreMetrics serves the process and request metrics with the database pool and the age of the oldest unpublished event.
func coreMetrics(ctx context.Context, pool *pgxpool.Pool) http.Handler {
	registry := prometheus.NewRegistry()
	gauge := func(name, help string, value func() float64) {
		promauto.With(registry).NewGaugeFunc(prometheus.GaugeOpts{Name: name, Help: help}, value)
	}
	gauge("core_db_pool_acquired_connections", "Connections in use.", func() float64 { return float64(pool.Stat().AcquiredConns()) })
	gauge("core_db_pool_max_connections", "Size limit of the pool.", func() float64 { return float64(pool.Stat().MaxConns()) })
	promauto.With(registry).NewCounterFunc(prometheus.CounterOpts{
		Name: "core_db_pool_empty_acquires_total", Help: "Acquires that waited for a connection.",
	}, func() float64 { return float64(pool.Stat().EmptyAcquireCount()) })
	gauge("core_outbox_oldest_pending_seconds", "Age of the oldest unpublished outbox event, NaN when unknown.", func() float64 {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		var created time.Time
		err := pool.QueryRow(ctx, "SELECT created_at FROM outbox WHERE published_at IS NULL ORDER BY id LIMIT 1").Scan(&created)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return 0
		case err != nil:
			return math.NaN()
		}
		return time.Since(created).Seconds()
	})
	return promhttp.HandlerFor(prometheus.Gatherers{prometheus.DefaultGatherer, registry}, promhttp.HandlerOpts{})
}
