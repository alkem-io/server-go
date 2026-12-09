package config

import (
	"crypto/x509"
	"errors"
	"net/url"
	"os"
	"strings"
)

// Search uses the shared Elasticsearch endpoint. An empty URL disables search.
type Search struct {
	URL, APIKey string
	CACert      []byte
}

func loadSearch(inputs *Inputs) (*Search, error) {
	if inputs.Get("ELASTICSEARCH_URL") == "" {
		return nil, nil
	}
	s := &Search{APIKey: inputs.Get("ELASTICSEARCH_API_KEY")}
	return s, s.connection(inputs)
}

func (s *Search) connection(inputs *Inputs) error {
	address := inputs.Get("ELASTICSEARCH_URL")
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || strings.ContainsAny(address, "?#") {
		return errors.New("ELASTICSEARCH_URL must be an absolute http or https URL without user-info, query or fragment")
	}
	s.URL = strings.TrimRight(address, "/")
	if path := inputs.Get("ELASTIC_TLS_CA_CERT_PATH"); path != "" {
		if s.CACert, err = os.ReadFile(path); err != nil || !x509.NewCertPool().AppendCertsFromPEM(s.CACert) { //nolint:gosec // operator-selected CA file
			return errors.New("ELASTIC_TLS_CA_CERT_PATH must name a readable PEM file holding a certificate")
		}
	}
	return nil
}
