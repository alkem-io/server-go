package search

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/elastic/elastic-transport-go/v8/elastictransport"
	"github.com/elastic/go-elasticsearch/v9"
)

// callTimeout bounds every call: no request of core waits for search, and the search root's own deadline is shorter.
const callTimeout = 10 * time.Second

// Index is search's one Elasticsearch client: the root's reads and the background writes, all under one index whose
// name is the configured prefix and the mapping version.
type Index struct {
	client *elasticsearch.Client
	name   string
}

type Config struct {
	URL, APIKey, Prefix string
	CACert              []byte // the only trust root when set, else the system roots
}

// New builds the client and calls no one: core starts and serves while Elasticsearch is down.
func New(c Config) (*Index, error) {
	options := []elasticsearch.Option{elasticsearch.WithAddresses(c.URL), elasticsearch.WithTransportOptions(elastictransport.WithDisableRetry())}
	if c.APIKey != "" {
		options = append(options, elasticsearch.WithAPIKey(c.APIKey))
	}
	if len(c.CACert) != 0 {
		options = append(options, elasticsearch.WithCACert(c.CACert))
	}
	client, err := elasticsearch.New(options...)
	if err != nil {
		return nil, errors.New("elasticsearch client could not be built")
	}
	return &Index{client: client, name: c.Prefix + "-entities-v" + mappingVersion}, nil
}

func (s *Index) Name() string { return s.name }

// StatusError is an answer's HTTP status and Elasticsearch error type only: a body can echo a term or indexed text.
type StatusError struct {
	Status int
	Type   string
}

func (e StatusError) Error() string {
	return fmt.Sprintf("elasticsearch answered %d %s", e.Status, e.Type)
}

// do calls path under the one index, so no call names another. A transport failure is reported by its Go type only:
// its text quotes the address.
func (s *Index) do(ctx context.Context, method, path string, body []byte, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "/"+s.name+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.HasPrefix(path, "/_bulk") {
		req.Header.Set("Content-Type", "application/x-ndjson")
	}
	res, err := s.client.Perform(req)
	if err != nil {
		if inner := errors.Unwrap(err); inner != nil {
			err = inner
		}
		return fmt.Errorf("elasticsearch unreachable: %T", err)
	}
	defer func() { _, _ = io.Copy(io.Discard, res.Body); _ = res.Body.Close() }()
	if res.StatusCode >= http.StatusMultipleChoices {
		var refusal struct {
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		_ = json.NewDecoder(res.Body).Decode(&refusal)
		return StatusError{res.StatusCode, refusal.Error.Type}
	}
	if out != nil && json.NewDecoder(res.Body).Decode(out) != nil {
		return errors.New("elasticsearch answer not understood")
	}
	return nil
}
