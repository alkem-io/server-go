package search

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

// EnsureReadAlias creates the first read target before startup queues a pass.
func (s *Index) EnsureReadAlias(ctx context.Context) error {
	var status StatusError
	err := s.request(ctx, http.MethodHead, "/_alias/"+s.alias, nil, nil)
	if !errors.As(err, &status) || status.Status != http.StatusNotFound {
		return err
	}
	target := s.prior
	err = s.request(ctx, http.MethodHead, "/"+target, nil, nil)
	if errors.As(err, &status) && status.Status == http.StatusNotFound {
		target = s.name
	} else if err != nil {
		return err
	}
	return s.updateAlias(ctx, target, "")
}

func (s *Index) ServesCurrent(ctx context.Context) (bool, error) {
	return s.hasAlias(ctx, s.name)
}

func (s *Index) hasAlias(ctx context.Context, index string) (bool, error) {
	err := s.request(ctx, http.MethodHead, "/"+index+"/_alias/"+s.alias, nil, nil)
	var status StatusError
	if errors.As(err, &status) && status.Status == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}

// Publish switches the read alias after the first complete, searchable pass of the new index.
func (s *Index) Publish(ctx context.Context) error {
	current, err := s.ServesCurrent(ctx)
	if err != nil || current {
		return err
	}
	var refresh struct {
		Shards struct{ Failed int } `json:"_shards"`
	}
	if err := s.do(ctx, http.MethodPost, "/_refresh", nil, &refresh); err != nil {
		return err
	}
	if refresh.Shards.Failed != 0 {
		return errors.New("search index refresh incomplete")
	}
	var targets map[string]json.RawMessage
	err = s.request(ctx, http.MethodGet, "/_alias/"+s.alias, nil, &targets)
	var status StatusError
	if err != nil && (!errors.As(err, &status) || status.Status != http.StatusNotFound) {
		return err
	}
	if len(targets) > 1 {
		return errors.New("search alias has more than one target")
	}
	for prior := range targets {
		if prior == s.name {
			return nil
		}
		return s.updateAlias(ctx, s.name, prior)
	}
	return s.updateAlias(ctx, s.name, "")
}

func (s *Index) updateAlias(ctx context.Context, target, remove string) error {
	actions := []map[string]any{}
	if remove != "" {
		actions = append(actions, map[string]any{"remove": map[string]any{"index": remove, "alias": s.alias, "must_exist": true}})
	}
	// A single write-index marker makes Elasticsearch reject a stale startup
	// attempt to add v1 after the full pass already moved the alias to v2.
	actions = append(actions, map[string]any{"add": map[string]any{"index": target, "alias": s.alias, "is_write_index": true}})
	body, _ := json.Marshal(map[string]any{"actions": actions})
	var answer struct {
		Acknowledged bool `json:"acknowledged"`
		Errors       bool `json:"errors"`
	}
	if err := s.request(ctx, http.MethodPost, "/_aliases", body, &answer); err != nil {
		return err
	}
	if !answer.Acknowledged || answer.Errors {
		return errors.New("search alias update incomplete")
	}
	return nil
}
