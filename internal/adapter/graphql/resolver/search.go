package resolver

import (
	"context"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *queryResolver) Search(ctx context.Context, input model.SearchInput) ([]model.SearchBucket, error) {
	if err := mounted(r.Svc.Search); err != nil {
		return nil, err
	}
	// One request ranks up to five buckets: an operation may not multiply that by aliasing the root.
	searches, operation := 0, graphql.GetOperationContext(ctx)
	for _, field := range graphql.CollectFields(operation, operation.Operation.SelectionSet, []string{"Query"}) {
		if field.Name == "search" {
			searches++
		}
	}
	if searches > 1 {
		return nil, domain.ErrInvalid
	}
	request := app.SearchRequest{Terms: input.Terms, Scope: input.Scope, Stage: input.Stage, Categories: input.Categories, Size: 4}
	if input.Size != nil {
		request.Size = *input.Size
	}
	for _, typ := range input.Types {
		request.Types = append(request.Types, string(typ))
	}
	if input.Cursors != nil {
		values, ok := input.Cursors.(map[string]any)
		if !ok {
			return nil, domain.ErrInvalid
		}
		request.Cursors = make(map[string]string, len(values))
		for category, value := range values {
			if request.Cursors[category], ok = value.(string); !ok || request.Cursors[category] == "" {
				return nil, domain.ErrInvalid
			}
		}
	}
	request.Selection, request.Count = searchSelection(ctx)
	buckets, err := r.Svc.Search.Search(ctx, request)
	if err != nil {
		return nil, err
	}
	return searchBuckets(buckets)
}

func searchSelection(ctx context.Context) (app.SpaceSelection, bool) {
	var nodes []ast.SelectionSet
	count, parents := false, false
	operation := graphql.GetOperationContext(ctx)
	for _, field := range graphql.CollectFieldsCtx(ctx, nil) {
		count = count || field.Name == "total"
		if field.Name != "hits" {
			continue
		}
		for _, child := range graphql.CollectFields(operation, field.Selections, nil) {
			if child.Name == "node" || child.Name == "space" || child.Name == "parentPost" {
				nodes = append(nodes, child.Selections)
				parents = parents || child.Name == "space"
			}
		}
	}
	selection := nodeSelection(operation, nodes...)
	selection.Parents = selection.Parents || parents
	return selection, count
}

// searchBuckets renders each hit through the face read as the requesting actor; a hit whose node that read does not
// return is left out.
func searchBuckets(buckets []app.SearchBucket) ([]model.SearchBucket, error) {
	result := make([]model.SearchBucket, 0, len(buckets))
	parents := make(map[uuid.UUID]*model.Space)
	for _, bucket := range buckets {
		hits := make([]model.SearchHit, 0, len(bucket.Hits))
		for _, hit := range bucket.Hits {
			out, err := searchHit(hit, bucket.Faces, parents)
			if err != nil {
				return nil, err
			}
			if out != nil {
				hits = append(hits, *out)
			}
		}
		result = append(result, model.SearchBucket{Category: bucket.Category, Total: bucket.Total, Cursor: bucket.Cursor, Hits: hits})
	}
	return result, nil
}

// searchHit renders one hit. A space hit's space is the top-most visible space above it, the hit itself at the top level;
// a content hit's is its nearest space when the actor may see it.
func searchHit(hit app.SearchHit, faces app.BootDocument, parents map[uuid.UUID]*model.Space) (*model.SearchHit, error) {
	header := faces[hit.ID]
	node, err := bootNodeWithParents(header, faces, parents)
	if err != nil || node == nil {
		return nil, err
	}
	out := &model.SearchHit{Node: node, Score: hit.Score, Matched: hit.Matched}
	if header.Type == "space" {
		root := header
		for root.ParentID != nil && *root.ParentID != root.ID {
			next := faces[*root.ParentID]
			if next == nil || next.Type != "space" || !next.FaceVisible() {
				break
			}
			root = next
		}
		out.Space = bootSpaceWith(root, faces, parents)
	} else if hit.Space != nil {
		if space := faces[*hit.Space]; space != nil && space.FaceVisible() {
			out.Space = bootSpaceWith(space, faces, parents)
		}
	}
	if hit.ParentPost != nil {
		out.ParentPost, err = bootPost(faces[*hit.ParentPost], faces)
	}
	return out, err
}
