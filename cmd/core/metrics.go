package main

import (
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
// The age is read under the scrape's own request, so the scraper's timeout is the only bound.
func coreMetrics(pool *pgxpool.Pool) http.Handler {
	registry := prometheus.NewRegistry()
	gauge := func(name, help string, value func() float64) {
		promauto.With(registry).NewGaugeFunc(prometheus.GaugeOpts{Name: name, Help: help}, value)
	}
	gauge("core_db_pool_acquired_connections", "Connections in use.", func() float64 { return float64(pool.Stat().AcquiredConns()) })
	gauge("core_db_pool_max_connections", "Size limit of the pool.", func() float64 { return float64(pool.Stat().MaxConns()) })
	promauto.With(registry).NewCounterFunc(prometheus.CounterOpts{
		Name: "core_db_pool_empty_acquires_total", Help: "Acquires that waited for a connection.",
	}, func() float64 { return float64(pool.Stat().EmptyAcquireCount()) })
	oldest := promauto.With(registry).NewGauge(prometheus.GaugeOpts{
		Name: "core_outbox_oldest_pending_seconds", Help: "Age of the oldest unpublished outbox event, NaN when unknown.",
	})
	metrics := promhttp.HandlerFor(prometheus.Gatherers{prometheus.DefaultGatherer, registry}, promhttp.HandlerOpts{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var created time.Time
		err := pool.QueryRow(r.Context(), "SELECT created_at FROM outbox WHERE published_at IS NULL ORDER BY id LIMIT 1").Scan(&created)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			oldest.Set(0)
		case err != nil:
			oldest.Set(math.NaN())
		default:
			oldest.Set(time.Since(created).Seconds())
		}
		metrics.ServeHTTP(w, r)
	})
}
