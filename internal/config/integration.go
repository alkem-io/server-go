package config

import (
	"os"
	"time"
)

// integrationTransactionTimeout is the bound the live-database tests run under: long enough never to interfere with a
// test, a test fixture and not a platform policy (production reads DB_TRANSACTION_TIMEOUT).
const integrationTransactionTimeout = 5 * time.Minute

func IntegrationDatabaseURL() string           { return os.Getenv("DATABASE_URL") }
func IntegrationNATSURL() string               { return os.Getenv("NATS_URL") }
func IntegrationElasticsearchURL() string      { return os.Getenv("ELASTICSEARCH_URL") }
func IntegrationRedisAddr() string             { return os.Getenv("REDIS_ADDR") }
func IntegrationLatencyReportOnly() bool       { return os.Getenv("LATENCY_REPORT_ONLY") == "true" }
func IntegrationLatencyCredentials() string    { return os.Getenv("LATENCY_CREDENTIALS") }
func IntegrationBootEvidenceDirectory() string { return os.Getenv("BOOT_EVIDENCE_DIR") }

// IntegrationDB is the database configuration of the live-database tests. A test pool opens one connection up front,
// not the sixteen a serving Core keeps warm: every test has its own database, so the floor multiplies by the tests
// that run at once.
func IntegrationDB() DB {
	return DB{URL: IntegrationDatabaseURL(), TransactionTimeout: integrationTransactionTimeout, PoolMin: 1}
}
