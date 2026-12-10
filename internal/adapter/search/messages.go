package search

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

func (s *Index) RankMessages(ctx context.Context, query app.MessageSearchQuery, rooms []uuid.UUID) ([]app.MessageSearchHit, error) {
	request := map[string]any{
		"_source": []string{"ancestors", "message_ts", "message_revision"},
		"size":    app.SearchRankLimit, "track_total_hits": false,
		"sort": []map[string]string{{"message_ts": "desc"}, {"id": "desc"}},
		"query": map[string]any{"bool": map[string]any{
			"filter": []any{term("entity_type", "message"), map[string]any{"terms": map[string]any{"ancestors": rooms}}},
			"must":   map[string]any{"match": map[string]string{"content": query.Term}},
		}},
		"highlight": map[string]any{"fields": map[string]any{"content": map[string]int{"number_of_fragments": 0}},
			"pre_tags": []string{"\x01"}, "post_tags": []string{"\x02"}},
	}
	if query.CursorID != uuid.Nil {
		request["search_after"] = []any{query.CursorTS, query.CursorID}
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	var answer struct {
		TimedOut bool                 `json:"timed_out"`
		Shards   struct{ Failed int } `json:"_shards"`
		Hits     struct {
			Hits []struct {
				hit
				Source struct {
					Rooms    []uuid.UUID `json:"ancestors"`
					TS       int64       `json:"message_ts"`
					Revision uuid.UUID   `json:"message_revision"`
				} `json:"_source"`
			}
		}
	}
	if err := s.request(ctx, http.MethodPost, "/"+s.alias+"/_search", body, &answer); err != nil {
		return nil, err
	}
	if answer.TimedOut || answer.Shards.Failed != 0 {
		return nil, errors.New("matrix search incomplete")
	}
	ranks := make([]app.MessageSearchHit, 0, len(answer.Hits.Hits))
	for _, row := range answer.Hits.Hits {
		if len(row.Source.Rooms) != 1 || row.Source.Revision == uuid.Nil {
			return nil, errors.New("matrix search candidate is incomplete")
		}
		rank := app.MessageSearchHit{SearchMessage: app.SearchMessage{
			ID: row.ID, RoomID: row.Source.Rooms[0], OriginServerTS: row.Source.TS, RevisionID: row.Source.Revision,
		}}
		for _, snippet := range row.Highlight["content"] {
			for _, matched := range highlightToken.FindAllStringSubmatch(snippet, -1) {
				rank.Highlights = append(rank.Highlights, strings.ToLower(matched[1]))
			}
		}
		ranks = append(ranks, rank)
	}
	return ranks, nil
}
