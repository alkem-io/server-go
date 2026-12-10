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

	"github.com/alkem-io/server-go/internal/logging"
)

// callTimeout bounds every call: no request of core waits for search, and the search root's own deadline is shorter.
const callTimeout = 10 * time.Second

// Index reads through the search alias and writes to the index for the compiled mapping.
type Index struct {
	client *elasticsearch.Client
	name   string
	alias  string
	prior  string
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
	alias := c.Prefix + "-entities"
	return &Index{client: client, alias: alias, name: alias + "-v" + mappingVersion, prior: alias + "-v1"}, nil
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

// knownErrorTypes are the Elasticsearch error types a log may name. The type comes from the answer body, so any
// other value stays out of the log and only the status is named.
var knownErrorTypes = map[string]logging.Diagnostic{
	"security_exception":                  "security_exception",
	"index_not_found_exception":           "index_not_found_exception",
	"resource_already_exists_exception":   "resource_already_exists_exception",
	"illegal_argument_exception":          "illegal_argument_exception",
	"mapper_parsing_exception":            "mapper_parsing_exception",
	"query_shard_exception":               "query_shard_exception",
	"search_phase_execution_exception":    "search_phase_execution_exception",
	"parsing_exception":                   "parsing_exception",
	"x_content_parse_exception":           "x_content_parse_exception",
	"version_conflict_engine_exception":   "version_conflict_engine_exception",
	"document_missing_exception":          "document_missing_exception",
	"cluster_block_exception":             "cluster_block_exception",
	"es_rejected_execution_exception":     "es_rejected_execution_exception",
	"circuit_breaking_exception":          "circuit_breaking_exception",
	"no_shard_available_action_exception": "no_shard_available_action_exception",
	"status_exception":                    "status_exception",
}

func (s *Index) do(ctx context.Context, method, path string, body []byte, out any) error {
	return s.request(ctx, method, "/"+s.name+path, body, out)
}

// A transport failure is reported by Go type because its text quotes the address.
func (s *Index) request(ctx context.Context, method, path string, body []byte, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.HasPrefix(path, "/"+s.name+"/_bulk") {
		req.Header.Set("Content-Type", "application/x-ndjson")
	}
	res, err := s.client.Perform(req)
	if err != nil {
		if inner := errors.Unwrap(err); inner != nil {
			err = inner
		}
		return logging.Diagnostic(fmt.Sprintf("elasticsearch unreachable: %T", err))
	}
	defer func() { _, _ = io.Copy(io.Discard, res.Body); _ = res.Body.Close() }()
	if res.StatusCode >= http.StatusMultipleChoices {
		var refusal struct {
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		_ = json.NewDecoder(res.Body).Decode(&refusal)
		refused := StatusError{res.StatusCode, refusal.Error.Type}
		detail := logging.Diagnostic(fmt.Sprintf("elasticsearch answered %d", res.StatusCode))
		if known, ok := knownErrorTypes[refused.Type]; ok {
			detail += " " + known
		}
		return detail.Annotate(refused)
	}
	if out != nil && json.NewDecoder(res.Body).Decode(out) != nil {
		return errors.New("elasticsearch answer not understood")
	}
	return nil
}
