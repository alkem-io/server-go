package postgres

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func (s *Store) ReadSpaceTags(ctx context.Context, space uuid.UUID, stage *uuid.UUID) ([]app.TagCount, error) {
	tags, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]string, error) {
		return bound.q.ReadSpaceTagOccurrences(ctx, sqlc.ReadSpaceTagOccurrencesParams{Space: space, Stage: stage})
	})
	if err != nil {
		return nil, fmt.Errorf("space tags: %w", mapErr(err))
	}
	return countSpaceTags(tags), nil
}

func countSpaceTags(tags []string) []app.TagCount {
	count := make(map[string]int)
	for _, tag := range tags {
		count[tag]++
	}
	result := make([]app.TagCount, 0, len(count))
	for tag, total := range count {
		result = append(result, app.TagCount{Tag: tag, Count: total})
	}
	alphabet := collate.New(language.Und)
	slices.SortFunc(result, func(a, b app.TagCount) int {
		if order := cmp.Compare(b.Count, a.Count); order != 0 {
			return order
		}
		return cmp.Or(alphabet.CompareString(a.Tag, b.Tag), cmp.Compare(a.Tag, b.Tag))
	})
	return result
}
