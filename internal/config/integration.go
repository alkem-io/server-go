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

// IntegrationRegistryTemplate names the migrated template a job provisioned for testkit.RegistryDatabase to copy.
// IntegrationProvisionRegistryTemplate names the template that job setup asks TestRegistryTemplateBuild to build.
func IntegrationRegistryTemplate() string { return os.Getenv("TESTKIT_REGISTRY_TEMPLATE") }
func IntegrationProvisionRegistryTemplate() string {
	return os.Getenv("TESTKIT_PROVISION_REGISTRY_TEMPLATE")
}

// IntegrationDB is the database configuration of the live-database tests.
func IntegrationDB() DB {
	return DB{URL: IntegrationDatabaseURL(), TransactionTimeout: integrationTransactionTimeout}
}
