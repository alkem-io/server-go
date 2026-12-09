package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func reportingEnvironment(t *testing.T) {
	t.Helper()
	spacesCoreEnvironment(t)
	t.Setenv("ELASTICSEARCH_URL", "https://es.example:9200")
	t.Setenv("ELASTICSEARCH_API_KEY", "test-key")
	t.Setenv("ELASTIC_INDEX_ACTIVITY_NAME", "contribution-events-phoenix-test")
	t.Setenv("ENVIRONMENT", "sandbox")
	t.Setenv("ELASTIC_TLS_CA_CERT_PATH", "")
}

func reportingCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestReportingConfiguration(t *testing.T) {
	t.Run("off when the index name is unset or empty, whatever else is set", func(t *testing.T) {
		reportingEnvironment(t) // the address also serves search: alone it does not switch reporting on
		t.Setenv("ELASTIC_INDEX_ACTIVITY_NAME", "")
		cfg, err := LoadCore()
		require.NoError(t, err)
		require.Nil(t, cfg.Reporting)
		require.NoError(t, os.Unsetenv("ELASTIC_INDEX_ACTIVITY_NAME"))
		cfg, err = LoadCore()
		require.NoError(t, err)
		require.Nil(t, cfg.Reporting)
	})
	t.Run("on with all four settings", func(t *testing.T) {
		reportingEnvironment(t)
		t.Setenv("NATS_URL", "nats://broker.example:4222")
		cfg, err := LoadCore()
		require.NoError(t, err)
		require.Equal(t, &Reporting{URL: "https://es.example:9200", APIKey: "test-key", Index: "contribution-events-phoenix-test",
			Environment: "sandbox"}, cfg.Reporting)
	})
	missingCA := filepath.Join(t.TempDir(), "missing.pem")
	noCertificate := filepath.Join(t.TempDir(), "empty.pem")
	require.NoError(t, os.WriteFile(noCertificate, []byte("not a certificate"), 0o600))
	for _, tc := range []struct{ key, value, want string }{
		{"ELASTICSEARCH_API_KEY", "", "ELASTICSEARCH_API_KEY"},
		{"ELASTIC_INDEX_ACTIVITY_NAME", "contribution-events*", "ELASTIC_INDEX_ACTIVITY_NAME"},
		{"ELASTIC_INDEX_ACTIVITY_NAME", "a,b", "ELASTIC_INDEX_ACTIVITY_NAME"},
		{"ENVIRONMENT", "", "ENVIRONMENT"},
		{"ELASTICSEARCH_URL", "", "ELASTICSEARCH_URL"},
		{"ELASTICSEARCH_URL", "ftp://x", "ELASTICSEARCH_URL"},
		{"ELASTICSEARCH_URL", "es.example:9200/path", "ELASTICSEARCH_URL"},
		{"ELASTICSEARCH_URL", "https://elastic:test-key@es.example", "ELASTICSEARCH_URL"},
		{"ELASTIC_TLS_CA_CERT_PATH", noCertificate, "ELASTIC_TLS_CA_CERT_PATH must name a PEM file holding a certificate"},
	} {
		t.Run("refuses "+tc.key+"="+tc.value, func(t *testing.T) {
			reportingEnvironment(t)
			t.Setenv(tc.key, tc.value)
			cfg, err := LoadCore()
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), "test-key")
			require.Nil(t, cfg)
		})
	}
	t.Run("preserves CA file read errors", func(t *testing.T) {
		reportingEnvironment(t)
		t.Setenv("ELASTIC_TLS_CA_CERT_PATH", missingCA)
		cfg, err := LoadCore()
		require.ErrorContains(t, err, "ELASTIC_TLS_CA_CERT_PATH")
		require.ErrorIs(t, err, os.ErrNotExist)
		require.Nil(t, cfg)
	})
	t.Run("ENVIRONMENT must be set explicitly", func(t *testing.T) {
		reportingEnvironment(t)
		require.NoError(t, os.Unsetenv("ENVIRONMENT"))
		cfg, err := LoadCore()
		require.ErrorContains(t, err, "ENVIRONMENT")
		require.NotContains(t, err.Error(), "test-key")
		require.Nil(t, cfg)
	})
	t.Run("keeps a configured CA", func(t *testing.T) {
		reportingEnvironment(t)
		ca := reportingCA(t)
		path := filepath.Join(t.TempDir(), "ca.pem")
		require.NoError(t, os.WriteFile(path, ca, 0o600))
		t.Setenv("ELASTIC_TLS_CA_CERT_PATH", path)
		cfg, err := LoadCore()
		require.NoError(t, err)
		require.Equal(t, ca, cfg.Reporting.CACert)
	})
	t.Run("accepts the settings in the core section", func(t *testing.T) {
		spacesCoreEnvironment(t)
		for _, key := range []string{"ELASTICSEARCH_URL", "ELASTICSEARCH_API_KEY", "ELASTIC_INDEX_ACTIVITY_NAME", "ELASTIC_TLS_CA_CERT_PATH"} {
			t.Setenv(key, "")
			require.NoError(t, os.Unsetenv(key))
		}
		path := filepath.Join(t.TempDir(), "alkemio.yml")
		require.NoError(t, os.WriteFile(path, []byte("core:\n  elasticsearch_url: http://es.example:9200\n  elasticsearch_api_key: test-key\n"+
			"  elastic_index_activity_name: contribution-events-phoenix-test\n  elastic_tls_ca_cert_path: \"\"\n"), 0o600))
		t.Setenv("ALKEMIO_CONFIG_PATH", path)
		cfg, err := LoadCore()
		require.NoError(t, err)
		require.Equal(t, "http://es.example:9200", cfg.Reporting.URL)
		require.Equal(t, "contribution-events-phoenix-test", cfg.Reporting.Index)
		require.Nil(t, cfg.Reporting.CACert)
	})
}
