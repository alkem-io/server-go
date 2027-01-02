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

// IntegrationDockerHostNetwork is set by hand where the Docker daemon runs inside the container the tests run in.
func IntegrationDockerHostNetwork() bool { return os.Getenv("TESTKIT_DOCKER_NETWORK") == "host" }

// IntegrationPlanGuardReport makes the SQL plan guard print the scans it accepted, with the reason for each.
func IntegrationPlanGuardReport() bool { return os.Getenv("SQL_PLAN_GUARD_REPORT") != "" }

// IntegrationPlanGuardStatements names the file the SQL plan guard writes the statements it audited to, the input of the
// plan audit on acceptance statistics (server-go#62); empty writes none.
func IntegrationPlanGuardStatements() string { return os.Getenv("SQL_PLAN_GUARD_STATEMENTS") }

// IntegrationDB is the database configuration of the live-database tests.
func IntegrationDB() DB {
	return DB{URL: IntegrationDatabaseURL(), TransactionTimeout: integrationTransactionTimeout}
}
