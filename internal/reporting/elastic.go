package reporting

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/alkem-io/server-go/internal/config"
)

// writeTimeout bounds how long one hung call holds the reporting consumer; nothing else waits on it.
var writeTimeout = 10 * time.Second

type writer struct {
	base, key string
	client    *http.Client
}

func newWriter(cfg config.Reporting) (*writer, error) {
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	roots.AppendCertsFromPEM(cfg.CACert) // the loader proved the file holds a certificate
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &writer{base: cfg.URL + "/" + cfg.Index + "/_create/", key: cfg.APIKey, client: client}, nil
}

// refusal is a write Elasticsearch refused: the status and its error type only, never the reason, which quotes values.
type refusal struct {
	status int
	kind   string
}

func (r refusal) Error() string {
	return fmt.Sprintf("elasticsearch refused the write: %d %s", r.status, r.kind)
}

// create writes one document create-only: 201 is written, 409 was written before.
func (w *writer) create(ctx context.Context, key string, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, w.base+url.PathEscape(key), bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "ApiKey "+w.key)
	request.Header.Set("Content-Type", "application/json")
	response, err := w.client.Do(request)
	if err != nil { // its text quotes the URL and the address (the host, the index, the document id): only the type is kept
		return errors.Join(fmt.Errorf("elasticsearch transport failed: %T", errors.Unwrap(err)), ctx.Err())
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusCreated || response.StatusCode == http.StatusConflict {
		return nil
	}
	var refused struct {
		Error struct{ Type string } `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&refused)
	return refusal{response.StatusCode, refused.Error.Type}
}
