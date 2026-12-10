package search

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

var textFields = []string{"display_name^3", "tags^2", "tagline", "description", "location", "content", "why", "who"}

type hit struct {
	ID        uuid.UUID           `json:"_id"`
	Score     float64             `json:"_score"`
	Highlight map[string][]string `json:"highlight"`
}

func (s *Index) Rank(ctx context.Context, criteria app.SearchCriteria) ([]app.SearchRank, error) {
	hits, err := s.query(ctx, criteria, nil)
	if err != nil {
		return nil, err
	}
	out := make([]app.SearchRank, 0, len(hits))
	for _, h := range hits {
		out = append(out, app.SearchRank{ID: h.ID, Score: h.Score})
	}
	return out, nil
}

var highlightToken = regexp.MustCompile("\x01([^\x02]+)\x02")

func (s *Index) Match(ctx context.Context, criteria app.SearchCriteria, ids []uuid.UUID) (map[uuid.UUID][]string, error) {
	hits, err := s.query(ctx, criteria, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID][]string, len(hits))
	for _, h := range hits {
		var terms []string
		for _, snippets := range h.Highlight {
			for _, snippet := range snippets {
				for _, match := range highlightToken.FindAllStringSubmatch(snippet, -1) {
					terms = append(terms, strings.ToLower(match[1]))
				}
			}
		}
		slices.Sort(terms)
		out[h.ID] = slices.Compact(terms)
	}
	return out, nil
}

// query ranks the criteria's matches: a category's type set as tuples of type, kinds and position, then scope, stage and
// a space's depth. Terms travel only as the multi_match query value: they are never read as a query language.
func (s *Index) query(ctx context.Context, criteria app.SearchCriteria, highlight []uuid.UUID) ([]hit, error) {
	if criteria.Category != "" && len(criteria.Tuples) == 0 {
		return nil, nil
	}
	filter := []any{}
	if len(criteria.Tuples) != 0 {
		tuples := make([]any, len(criteria.Tuples))
		for i, t := range criteria.Tuples {
			must := []any{term("entity_type", t.EntityType)}
			if len(t.Kinds) > 0 {
				must = append(must, map[string]any{"terms": map[string]any{"kind": t.Kinds}})
			}
			if t.Position != "any" {
				must = append(must, term("position", t.Position))
			}
			tuples[i] = map[string]any{"bool": map[string]any{"filter": must}}
		}
		filter = append(filter, map[string]any{"bool": map[string]any{"should": tuples, "minimum_should_match": 1}})
	}
	if criteria.Scope != nil {
		filter = append(filter, term("ancestors", *criteria.Scope))
	}
	if criteria.Stage != nil {
		filter = append(filter, term("stage_id", *criteria.Stage))
	}
	if len(criteria.Types) == 1 { // a top-level space has depth 0
		depth := map[string]any{"range": map[string]any{"depth": map[string]int{"gte": 1}}}
		if criteria.Types[0] == "SPACE" {
			depth = term("depth", 0)
		}
		filter = append(filter, depth)
	}
	body := map[string]any{"_source": false, "size": app.SearchRankLimit, "track_total_hits": false,
		"sort": []any{map[string]string{"_score": "desc"}, map[string]string{"id": "desc"}}}
	if highlight != nil {
		body["size"] = len(highlight)
		filter = append(filter, map[string]any{"ids": map[string]any{"values": highlight}})
		fields := make(map[string]any, len(textFields))
		for _, name := range textFields {
			field, _, _ := strings.Cut(name, "^")
			fields[field] = map[string]int{"number_of_fragments": 0}
		}
		body["highlight"] = map[string]any{"fields": fields, "pre_tags": []string{"\x01"}, "post_tags": []string{"\x02"}}
	}
	body["query"] = map[string]any{"bool": map[string]any{"filter": filter, "must": map[string]any{
		"multi_match": map[string]any{"query": strings.Join(criteria.Terms, " "), "type": "most_fields", "fields": textFields},
	}}}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	var response struct {
		Hits struct{ Hits []hit }
	}
	err = s.request(ctx, http.MethodPost, "/"+s.alias+"/_search", raw, &response)
	return response.Hits.Hits, err
}

func term(field string, value any) map[string]any {
	return map[string]any{"term": map[string]any{field: value}}
}
