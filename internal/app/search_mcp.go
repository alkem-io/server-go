package app

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// mcpSearchResults is search_content's default: legacy's 40 results over all categories, shared among them.
const mcpSearchResults = 40

func mcpSearchTerms(query string) []string {
	terms := strings.Fields(query)
	return terms[:min(len(terms), 5)]
}

func (s *SearchService) MCPContent(ctx context.Context, query string, limit float64) ([]string, []SearchBucket, error) {
	terms := mcpSearchTerms(query)
	if len(terms) == 0 {
		return nil, nil, domain.ErrInvalid
	}
	if s == nil || len(s.Declarations.Categories) == 0 {
		return nil, nil, domain.ErrUnavailable
	}
	size := max(1, mcpSearchResults/len(s.Declarations.Categories))
	if limit > 0 {
		size = max(1, int(min(limit, SearchBucketLimit)))
	}
	buckets, err := s.Search(ctx, SearchRequest{Terms: terms, Size: size,
		Selection: SpaceSelection{Fields: []string{"id", "url", "depth", "docType", "about", "displayName"},
			ActorFields: []string{"id", "url", "about", "displayName"}, Parents: true}})
	// Legacy puts responses before document framings when their visible scores tie.
	framing, response := -1, -1
	for i, category := range s.Declarations.Categories {
		for _, tuple := range category.Tuples {
			switch {
			case tuple.Position == "response":
				response = i
			case tuple.Position == "callout" && tuple.EntityType == "document":
				framing = i
			}
		}
	}
	if err == nil && framing >= 0 && framing < response {
		framed := buckets[framing]
		copy(buckets[framing:response], buckets[framing+1:response+1])
		buckets[response] = framed
	}
	return terms, buckets, err
}

type MCPTemplateSearchPage struct {
	Hits  []MCPTemplateCandidate
	Faces BootDocument
	Total int
}

func (s *SearchService) MCPTemplates(ctx context.Context, query string, pack *uuid.UUID, kinds []string, size int) (MCPTemplateSearchPage, error) {
	var page MCPTemplateSearchPage
	terms := searchTerms(mcpSearchTerms(query))
	if len(terms) == 0 {
		return page, domain.ErrInvalid
	}
	release, err := s.acquireSearch(ctx)
	if err != nil {
		return page, err
	}
	defer release()
	// The v1 alias can serve ordinary hits while the new template index fills.
	current, err := s.Index.ServesCurrent(ctx)
	if err != nil {
		return page, fmt.Errorf("template search alias: %w: %w", domain.ErrUnavailable, err)
	}
	if !current {
		return page, domain.ErrUnavailable
	}
	ranks, err := s.Index.Rank(ctx, SearchCriteria{Terms: terms, Scope: pack,
		Tuples: []SearchTuple{{EntityType: "template", Kinds: kinds, Position: "any"}}})
	if err != nil {
		return page, fmt.Errorf("rank templates: %w: %w", domain.ErrUnavailable, err)
	}
	ids := make([]uuid.UUID, len(ranks))
	for i, rank := range ranks {
		ids[i] = rank.ID
	}
	err = s.Boot.Repository.WithReadScope(ctx, func(ctx context.Context) error {
		candidates, err := s.Reads.SearchTemplateCandidates(ctx, ids, pack, kinds)
		if err != nil {
			return err
		}
		page.Faces, err = s.Boot.MCPTemplateFaces(ctx, candidates)
		if err != nil {
			return err
		}
		if pack != nil && !page.Faces[*pack].Has("READ") {
			return domain.ErrNotFound
		}
		readable := slices.DeleteFunc(candidates, func(hit MCPTemplateCandidate) bool {
			return hit.Kind == "" || !page.Faces[hit.NodeID].Has("READ") || !page.Faces[hit.PackID].Has("READ")
		})
		page.Total, page.Hits = len(readable), readable[:min(size, len(readable))]
		return nil
	})
	return page, err
}

// MCPTemplateFaces reads the same narrow faces for ranked and listed templates.
func (s *BootService) MCPTemplateFaces(ctx context.Context, candidates []MCPTemplateCandidate) (BootDocument, error) {
	keys := make([]uuid.UUID, 0, len(candidates)*2)
	for _, candidate := range candidates {
		keys = append(keys, candidate.NodeID, candidate.PackID)
	}
	return s.Faces(ctx, nil, distinctFaceIDs(keys),
		SpaceSelection{Fields: []string{"id", "handle", "about", "displayName", "description", "tags"}})
}
