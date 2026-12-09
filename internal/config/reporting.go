package config

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// Reporting configures the contribution-events writer; it is on exactly when ELASTIC_INDEX_ACTIVITY_NAME is set. The
// address alone does not switch it on: ELASTICSEARCH_URL also serves search.
type Reporting struct {
	URL, APIKey, Index, Environment string
	CACert                          []byte
}

// The index name is interpolated into the request path, and the verification harness uses a superuser key: no comma,
// wildcard or slash.
var reportingIndex = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

func loadReporting(inputs *Inputs) (*Reporting, error) {
	index := inputs.Get("ELASTIC_INDEX_ACTIVITY_NAME")
	if index == "" {
		return nil, nil
	}
	address := inputs.Get("ELASTICSEARCH_URL")
	parsed, err := url.Parse(address)
	environment, _ := inputs.Lookup("ENVIRONMENT") // core's "dev" default must not name the documents' environment
	r := &Reporting{URL: strings.TrimRight(address, "/"), APIKey: inputs.Get("ELASTICSEARCH_API_KEY"), Index: index, Environment: environment}
	switch {
	case !reportingIndex.MatchString(r.Index):
		return nil, errors.New("ELASTIC_INDEX_ACTIVITY_NAME must be one index name, ^[a-z0-9][a-z0-9._-]*$")
	case err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || strings.ContainsAny(address, "?#"):
		return nil, errors.New("ELASTICSEARCH_URL is required when ELASTIC_INDEX_ACTIVITY_NAME is set: an absolute http or https URL without user-info, query or fragment")
	case r.APIKey == "":
		return nil, errors.New("ELASTICSEARCH_API_KEY is required when ELASTIC_INDEX_ACTIVITY_NAME is set")
	case r.Environment == "":
		return nil, errors.New("ENVIRONMENT must be set explicitly when ELASTIC_INDEX_ACTIVITY_NAME is set")
	}
	if path := inputs.Get("ELASTIC_TLS_CA_CERT_PATH"); path != "" {
		if r.CACert, err = os.ReadFile(path); err != nil { //nolint:gosec // operator-selected CA file
			return nil, fmt.Errorf("read ELASTIC_TLS_CA_CERT_PATH: %w", err)
		}
		if !x509.NewCertPool().AppendCertsFromPEM(r.CACert) {
			return nil, errors.New("ELASTIC_TLS_CA_CERT_PATH must name a PEM file holding a certificate")
		}
	}
	return r, nil
}
