package search

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/google/uuid"
)

// mappingVersion is part of the index name: a changed mapping is a new index, filled by its own backfill pass.
const mappingVersion = "3"

// mapping refuses unknown fields; for space and actor entries every text field is one their face discloses.
const mapping = `{"settings":{"number_of_shards":1},"mappings":{"dynamic":"strict","properties":{
 "id":{"type":"keyword"},"entity_type":{"type":"keyword"},"kind":{"type":"keyword"},"position":{"type":"keyword"},
 "depth":{"type":"byte"},"ancestors":{"type":"keyword"},"stage_id":{"type":"keyword"},"display_name":{"type":"text"},
 "tagline":{"type":"text"},"description":{"type":"text"},"location":{"type":"text"},"tags":{"type":"text"},
 "content":{"type":"text"},"why":{"type":"text"},"who":{"type":"text"},
 "message_ts":{"type":"long"},"message_revision":{"type":"keyword"}}}}`

// Document is one entry; Depth is a space's number of spaces above it.
type Document struct {
	ID          uuid.UUID   `json:"id"`
	EntityType  string      `json:"entity_type"`
	Kind        string      `json:"kind"`
	Position    string      `json:"position,omitempty"`
	Depth       *int        `json:"depth,omitempty"`
	Ancestors   []uuid.UUID `json:"ancestors,omitempty"`
	StageID     *uuid.UUID  `json:"stage_id,omitempty"`
	DisplayName string      `json:"display_name,omitempty"`
	Tagline     string      `json:"tagline,omitempty"`
	Description string      `json:"description,omitempty"`
	Location    string      `json:"location,omitempty"`
	Tags        []string    `json:"tags,omitempty"`
	Content     string      `json:"content,omitempty"`
	Why         string      `json:"why,omitempty"`
	Who         string      `json:"who,omitempty"`
	MessageTS   int64       `json:"message_ts,omitempty"`
	Revision    *uuid.UUID  `json:"message_revision,omitempty"`
}

// Ensure creates the index; an existing one must hold the compiled mapping, or search does not write to it.
func (s *Index) Ensure(ctx context.Context) error {
	var refused StatusError
	if err := s.do(ctx, http.MethodPut, "", []byte(mapping), nil); err == nil || !errors.As(err, &refused) ||
		refused.Type != "resource_already_exists_exception" {
		return err
	}
	var stored map[string]struct {
		Mappings any `json:"mappings"`
	}
	var want struct {
		Mappings any `json:"mappings"`
	}
	if err := s.do(ctx, http.MethodGet, "/_mapping", nil, &stored); err != nil {
		return err
	}
	_ = json.Unmarshal([]byte(mapping), &want)
	canonical, _ := json.Marshal(want.Mappings) // maps marshal with sorted keys: equal mappings are equal bytes
	if found, _ := json.Marshal(stored[s.name].Mappings); !bytes.Equal(canonical, found) {
		return errors.New("the search index holds another mapping")
	}
	return nil
}

// Count is the number of entries the index holds.
func (s *Index) Count(ctx context.Context) (int, error) {
	var answer struct {
		Count int `json:"count"`
	}
	err := s.do(ctx, http.MethodGet, "/_count", nil, &answer)
	return answer.Count, err
}
