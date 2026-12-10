package search

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/google/uuid"
)

// A moved subtree can be large, so one bulk request carries at most bulkLimit actions and is sent once it holds
// bulkBytes: Elasticsearch refuses a request over 100 MB, which Office/PDF bodies would otherwise reach.
const (
	bulkLimit = 500
	bulkBytes = 16 << 20
)

// Action writes Document under ID, or deletes ID when Document is nil. Writes carry no version: each re-reads current
// state, so a duplicate is idempotent.
type Action struct {
	ID       uuid.UUID
	Document *Document
}

// StoredKeys are the scope keys an entry holds.
type StoredKeys struct {
	Ancestors []uuid.UUID `json:"ancestors"`
	StageID   *uuid.UUID  `json:"stage_id"`
}

// Bulk sends the actions in bounded requests. It returns the rejected items by id with their status and
// error type, or an error when a whole request failed; a 429 anywhere is the cluster pushing back, so the batch is retried.
func (s *Index) Bulk(ctx context.Context, actions []Action) (map[uuid.UUID]string, error) {
	rejected := map[uuid.UUID]string{}
	var body bytes.Buffer
	first := 0
	for i, a := range actions {
		if a.Document == nil {
			fmt.Fprintf(&body, `{"delete":{"_id":"%s"}}`+"\n", a.ID)
		} else {
			line, _ := json.Marshal(a.Document) // ids, numbers, strings and string lists always marshal
			fmt.Fprintf(&body, `{"index":{"_id":"%s"}}`+"\n%s\n", a.ID, line)
		}
		if i+1 < len(actions) && i+1-first < bulkLimit && body.Len() < bulkBytes {
			continue
		}
		chunk := actions[first : i+1]
		var answer struct {
			Items []map[string]struct {
				Status int `json:"status"`
				Error  struct {
					Type string `json:"type"`
				} `json:"error"`
			} `json:"items"`
		}
		if err := s.do(ctx, http.MethodPost, "/_bulk?filter_path=errors,items.*.status,items.*.error.type", body.Bytes(), &answer); err != nil {
			return nil, err
		}
		if len(answer.Items) != len(chunk) {
			return nil, fmt.Errorf("elasticsearch answered %d of %d items", len(answer.Items), len(chunk))
		}
		for i, a := range chunk {
			for op, r := range answer.Items[i] {
				switch {
				case r.Status == http.StatusTooManyRequests:
					return nil, StatusError{r.Status, r.Error.Type}
				case r.Status < http.StatusMultipleChoices, op == "delete" && r.Status == http.StatusNotFound:
				default:
					rejected[a.ID] = fmt.Sprintf("%d %s", r.Status, r.Error.Type)
				}
			}
		}
		first, body = i+1, bytes.Buffer{}
	}
	return rejected, nil
}

// Stored returns the scope keys the index holds for ids; an id without an entry is absent.
func (s *Index) Stored(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]StoredKeys, error) {
	body, _ := json.Marshal(map[string]any{"ids": ids})
	var answer struct {
		Docs []struct {
			ID     uuid.UUID       `json:"_id"`
			Found  bool            `json:"found"`
			Source StoredKeys      `json:"_source"`
			Error  json.RawMessage `json:"error"`
		} `json:"docs"`
	}
	if err := s.do(ctx, http.MethodPost, "/_mget?_source_includes=ancestors,stage_id", body, &answer); err != nil {
		return nil, err
	}
	keys := map[uuid.UUID]StoredKeys{}
	for _, d := range answer.Docs {
		if len(d.Error) != 0 && !bytes.Equal(d.Error, []byte("null")) {
			return nil, fmt.Errorf("elasticsearch scope key lookup failed for an item")
		}
		if d.Found {
			keys[d.ID] = d.Source
		}
	}
	return keys, nil
}

// DeleteByAncestor removes every entry naming id among its ancestors.
func (s *Index) DeleteByAncestor(ctx context.Context, id uuid.UUID) error {
	// The delete only sees searchable documents. Refresh completed writes before it starts.
	var refresh struct {
		Shards struct{ Failed int } `json:"_shards"`
	}
	if err := s.do(ctx, http.MethodPost, "/_refresh", nil, &refresh); err != nil {
		return err
	}
	if refresh.Shards.Failed != 0 {
		return fmt.Errorf("elasticsearch pre-delete refresh incomplete: failed shards=%d", refresh.Shards.Failed)
	}
	body := fmt.Sprintf(`{"query":{"term":{"ancestors":"%s"}}}`, id)
	var answer struct {
		TimedOut         bool              `json:"timed_out"`
		Failures         []json.RawMessage `json:"failures"`
		VersionConflicts int               `json:"version_conflicts"`
	}
	if err := s.do(ctx, http.MethodPost, "/_delete_by_query?conflicts=proceed", []byte(body), &answer); err != nil {
		return err
	}
	if answer.TimedOut || len(answer.Failures) != 0 || answer.VersionConflicts != 0 {
		return fmt.Errorf("elasticsearch descendant deletion incomplete: timed out=%t, failures=%d, version conflicts=%d", answer.TimedOut, len(answer.Failures), answer.VersionConflicts)
	}
	return nil
}

// IDsAfter pages the entries' ids in id order, after the given one.
func (s *Index) IDsAfter(ctx context.Context, after *uuid.UUID, size int) ([]uuid.UUID, error) {
	query := map[string]any{"size": size, "_source": false, "sort": []any{map[string]string{"id": "asc"}}, "query": map[string]any{"match_all": map[string]any{}}}
	if after != nil {
		query["search_after"] = []uuid.UUID{*after}
	}
	body, _ := json.Marshal(query)
	var answer struct {
		TimedOut bool                 `json:"timed_out"`
		Shards   struct{ Failed int } `json:"_shards"`
		Hits     struct{ Hits []hit }
	}
	if err := s.do(ctx, http.MethodPost, "/_search", body, &answer); err != nil {
		return nil, err
	}
	if answer.TimedOut || answer.Shards.Failed != 0 {
		return nil, fmt.Errorf("elasticsearch index scan incomplete: timed out=%t, failed shards=%d", answer.TimedOut, answer.Shards.Failed)
	}
	ids := make([]uuid.UUID, len(answer.Hits.Hits))
	for i, h := range answer.Hits.Hits {
		ids[i] = h.ID
	}
	return ids, nil
}
