package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) ReadPosts(ctx context.Context, _ uuid.UUID, requests []app.PostReadRequest) ([]app.PostPage, error) {
	if len(requests) == 0 {
		return nil, nil
	}
	// All batches at one request depth share the same GraphQL selection.
	fields := requests[0].Fields
	batch := make([]any, len(requests))
	params := sqlc.ReadPostsParams{
		Requests: batch, Channels: make([]string, len(requests)), IncludeTasks: fields.Tasks, IncludeTaskDetails: fields.TasksNeedHeaders(),
		IncludeColumns: fields.Columns, IncludeContent: fields.Content,
		IncludeEvents: fields.Selects("availableEvents"), IncludeLinks: fields.Selects("links"),
		IncludeResponseCount:    fields.Selects("responseCount") || fields.Tasks && fields.SelectsTask("responseCount"),
		IncludePrivileges:       slices.Contains(fields.PostCan, "privileges"),
		IncludeTaskPrivilegeSet: slices.Contains(fields.TaskCan, "privileges"),
		CanPrivileges:           postCanOperands(fields.PostCan),
		TaskPrivileges:          postCanOperands(fields.TaskCan),
		IncludeTaskEvents:       fields.SelectsTask("availableEvents"),
	}
	for i, r := range requests {
		var kinds, responseKinds []string
		if len(r.Kinds) != 0 {
			kinds = r.Kinds
		}
		if len(r.ResponseKinds) != 0 {
			responseKinds = r.ResponseKinds
		}
		params.Channels[i] = string(r.ResponseChannel)
		batch[i] = pgtype.CompositeFields{
			r.Key, r.ID, r.Parent, r.Stage, kinds, responseKinds,
			append([]string{}, r.Tags...), append([]uuid.UUID{}, r.Labels...), r.Mine, r.Order,
			int64(r.First), r.After.ID, int64(r.After.SortOrder), r.After.CreatedAt, r.After.LastMessageAt,
		}
	}
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.PostPage, error) {
		rows, err := selectPostFeed(ctx, bound.q, params, requests, fields)
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && (pgErr.Code == "22P02" || pgErr.Code == "2202E") {
				return nil, fmt.Errorf("post read request: %w: %w", domain.ErrInvalid, err)
			}
			return nil, fmt.Errorf("read posts: %w", mapErr(err))
		}
		return foldPostPages(rows, requests, bound.registry.TypeOption("post", "stage_settings"))
	})
}

func postCanOperands(fields []string) []string {
	var operands []string
	for _, field := range fields {
		if privilege := app.PostCanPrivilege(field); privilege != "" && privilege != "READ" && !slices.Contains(operands, privilege) {
			operands = append(operands, privilege)
		}
	}
	return operands
}

// Manual feeds with no rich content use the same cursor and READ rules without planning the unused projections.
func selectPostFeed(ctx context.Context, q *sqlc.Queries, params sqlc.ReadPostsParams, requests []app.PostReadRequest, fields app.PostReadFields) ([]sqlc.ReadPostsRow, error) {
	if params.IncludeTasks || params.IncludeColumns || params.IncludeContent || params.IncludeEvents || params.IncludeLinks ||
		params.IncludePrivileges || slices.ContainsFunc(requests, func(r app.PostReadRequest) bool {
		return r.ID != nil || r.Parent == nil || r.Order != "MANUAL" || r.Mine ||
			len(r.Kinds)+len(r.ResponseKinds)+len(r.Tags)+len(r.Labels) != 0
	}) {
		return q.ReadPosts(ctx, params)
	}
	rows, err := q.ReadManualPostFeed(ctx, sqlc.ReadManualPostFeedParams{
		Requests: params.Requests, Channels: params.Channels, IncludeResponseCount: params.IncludeResponseCount, CanPrivileges: params.CanPrivileges,
		IncludeTagCounts: fields.TagCounts,
		IncludeDetails:   !fields.OrderOnly,
	})
	out := make([]sqlc.ReadPostsRow, len(rows))
	for i, row := range rows {
		out[i] = sqlc.ReadPostsRow(row)
	}
	return out, err
}

func foldPostPages(rows []sqlc.ReadPostsRow, requests []app.PostReadRequest, stageDefaults json.RawMessage) ([]app.PostPage, error) {
	pages := make([]app.PostPage, len(requests))
	positions := make(map[string]int, len(requests))
	for i, request := range requests {
		positions[request.Key] = i
		pages[i] = app.PostPage{Key: request.Key, Parent: request.Parent}
	}
	type rowKey struct {
		page int
		id   uuid.UUID
	}
	posts := map[rowKey]*app.PostDocument{}
	for _, row := range rows {
		position := positions[row.Key]
		page := &pages[position]
		page.Readable, page.Total = row.Readable, int(row.Total)
		if row.TagValues != nil {
			page.TagCounts = countSpaceTags(row.TagValues)
		}
		if row.ID == nil {
			continue
		}
		key := rowKey{position, *row.ID}
		post := posts[key]
		if post == nil {
			var err error
			post, err = postFromReadRow(row, stageDefaults)
			if err != nil {
				return nil, err
			}
			posts[key] = post
			if row.Task {
				post.BoardChild = true
				post.ReferenceOnly = !requests[position].Fields.TasksNeedHeaders()
				board := posts[rowKey{position, post.Parent}]
				board.BoardTasks = append(board.BoardTasks, post)
			} else {
				page.Rows = append(page.Rows, post)
			}
		}
		switch row.ItemKind {
		case "transition":
			post.Events = append(post.Events, *row.ItemValue)
		case "link":
			post.Links = append(post.Links, app.ActorLink{ID: *row.ItemID, Role: *row.ItemValue,
				URI: *row.ItemUri, Title: row.ItemTitle, Description: row.ItemDescription, SortOrder: int(*row.ItemSortOrder)})
		case "column":
			post.BoardColumns.Columns = append(post.BoardColumns.Columns, app.ChoiceWriteValue{ID: *row.ItemID,
				ChoiceInput: app.ChoiceInput{Value: *row.ItemValue, Description: row.ItemDescription,
					SortOrder: *row.ItemSortOrder, Settings: row.ItemSettings}})
		}
	}
	for _, post := range posts {
		slices.Sort(post.Events)
		slices.SortFunc(post.Links, func(a, b app.ActorLink) int {
			return cmp.Or(cmp.Compare(a.SortOrder, b.SortOrder), slices.Compare(a.ID[:], b.ID[:]))
		})
		if post.BoardColumns != nil {
			slices.SortFunc(post.BoardColumns.Columns, func(a, b app.ChoiceWriteValue) int {
				return cmp.Or(cmp.Compare(a.SortOrder, b.SortOrder), slices.Compare(a.ID[:], b.ID[:]))
			})
		}
	}
	return pages, nil
}

func postFromReadRow(row sqlc.ReadPostsRow, stageDefaults json.RawMessage) (*app.PostDocument, error) {
	post := &app.PostDocument{ID: *row.ID, Parent: *row.ParentID, Space: row.SpaceID,
		ContentKind: string(row.ContentKind.AuthzEntityKind), SortOrder: int(*row.SortOrder),
		Status: row.Status, PublishedAt: row.PublishedAt, CreatedAt: *row.CreatedAt,
		UpdatedAt: row.UpdatedAt, Activity: row.Activity, CommentsEnabled: row.CommentsEnabled,
		Privileges: row.Privileges, AllowedResponseTypes: row.AllowedResponseTypes,
		ResponseCounts: app.PostResponseCounts{Ordinary: int(row.OrdinaryCount), Submissions: int(row.SubmissionCount)}}
	post.ResponseCount = post.ResponseCounts.Count("", post.ContentKind)
	if family := app.PostResponseKind(post.ContentKind, post.AllowedResponseTypes); family != "" {
		post.ResponseKind = &family
	}
	post.ContentDocument = row.DocumentID
	if row.BoardSetID != uuid.Nil {
		post.BoardColumns = &app.TaskColumnSet{Set: app.StageWriteSet{ID: row.BoardSetID, Owner: post.ID,
			OwnerType: "post", Settings: row.BoardSettings, OwnerDefaults: stageDefaults}}
	}
	if len(row.ResponsePolicy) != 0 {
		var err error
		post.ResponsePolicy, err = app.ProjectPostResponsePolicy(row.ResponsePolicy, post.ContentKind, post.AllowedResponseTypes, "")
		if err != nil {
			return nil, fmt.Errorf("decode post response policy: %w", err)
		}
	}
	for _, setting := range []struct {
		raw    []byte
		target *map[string]any
	}{
		{row.ResponseDefaults, &post.ResponseDefaults}, {row.Settings, &post.Settings},
	} {
		if len(setting.raw) > 0 {
			if err := json.Unmarshal(setting.raw, setting.target); err != nil {
				return nil, fmt.Errorf("decode post settings: %w", err)
			}
		}
	}
	if row.StageID != nil {
		post.Stage = &app.PostStage{ID: *row.StageID, Name: *row.StageName, Description: row.StageDescription, SortOrder: int(*row.StageSortOrder)}
		if err := json.Unmarshal(row.StageSettings, &post.Stage.Settings); err != nil {
			return nil, fmt.Errorf("decode stage settings: %w", err)
		}
	}
	return post, nil
}
