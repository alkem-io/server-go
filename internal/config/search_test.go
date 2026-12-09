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

const searchTestAPIKey = "search-api-key-must-never-leak" //nolint:gosec // a fixture, not a credential

func TestSearchConfigurationUsesOnlyURLToEnable(t *testing.T) {
	spacesCoreEnvironment(t)
	t.Setenv("ELASTICSEARCH_API_KEY", searchTestAPIKey)
	t.Setenv("ELASTIC_TLS_CA_CERT_PATH", "")
	t.Setenv("SEARCH_INDEX_PREFIX", "unused")
	t.Setenv("ELASTICSEARCH_URL", "")
	cfg, err := LoadCore()
	require.NoError(t, err)
	require.Nil(t, cfg.Search)

	require.NoError(t, os.Unsetenv("SEARCH_INDEX_PREFIX"))
	t.Setenv("ELASTICSEARCH_URL", "https://elastic.test:9200/proxy/")
	t.Setenv("ELASTIC_TLS_CA_CERT_PATH", searchTestCA(t, true))
	cfg, err = LoadCore()
	require.NoError(t, err)
	require.Equal(t, "https://elastic.test:9200/proxy", cfg.Search.URL)
	require.Equal(t, searchTestAPIKey, cfg.Search.APIKey)
	require.NotEmpty(t, cfg.Search.CACert)
}

func TestSearchConfigurationRefusesInvalidSettings(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"ELASTICSEARCH_URL", "elastic.test:9200"},
		{"ELASTICSEARCH_URL", "ftp://elastic.test:9200"},
		{"ELASTICSEARCH_URL", "https://user:" + searchTestAPIKey + "@elastic.test"},
		{"ELASTICSEARCH_URL", "https://elastic.test:9200/proxy/index?query=invalid"},
		{"ELASTIC_TLS_CA_CERT_PATH", "/nonexistent/ca.pem"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spacesCoreEnvironment(t)
			t.Setenv("ELASTICSEARCH_URL", "http://elastic.test:9200")
			t.Setenv(tc.name, tc.value)
			_, err := LoadCore()
			require.ErrorContains(t, err, tc.name)
			require.NotContains(t, err.Error(), tc.value)
		})
	}
}

// searchTestCA writes a PEM file holding a fresh self-signed certificate, or a PEM block that is not one.
func searchTestCA(t *testing.T, certificate bool) string {
	t.Helper()
	block := &pem.Block{Type: "PRIVATE KEY", Bytes: []byte("not a certificate")}
	if certificate {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "search test CA"},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
		der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
		require.NoError(t, err)
		block = &pem.Block{Type: "CERTIFICATE", Bytes: der}
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(block), 0o600))
	return path
}
