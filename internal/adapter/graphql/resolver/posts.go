package resolver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

func (r *queryResolver) Post(ctx context.Context, id uuid.UUID) (*model.Post, error) {
	return r.readPost(ctx, id, nil, app.BootFieldsFrom(ctx).PostSelections, selectedPostReadFields(ctx, false))
}

func (r *queryResolver) readPost(ctx context.Context, id uuid.UUID, parent *uuid.UUID, responses []app.PostSelection, fields app.PostReadFields) (*model.Post, error) {
	if err := mounted(r.Svc.Post); err != nil {
		return nil, err
	}
	result, err := r.Svc.Post.Read(ctx, app.PostFilter{ID: &id, Parent: parent, Order: "MANUAL"}, 1, nil, responses, fields)
	if err != nil {
		return nil, err
	}
	if result.Posts[id] == nil {
		return nil, nil
	}
	return bootPost(result.Headers[id], result.Headers)
}

func (r *queryResolver) SpacePosts(ctx context.Context, space uuid.UUID, stage *uuid.UUID, kinds, responseKinds, tags []string, labels []uuid.UUID, order *model.PostOrder, first *int, after *string) (*model.PostConnection, error) {
	if err := mounted(r.Svc.Post); err != nil {
		return nil, err
	}
	ordering := "MANUAL"
	if order != nil {
		ordering = string(*order)
	}
	size := 20
	if first != nil {
		size = *first
	}
	fields := selectedPostReadFields(ctx, true)
	fields.TagCounts = selectsField(graphql.GetOperationContext(ctx), "tagCounts", graphql.GetFieldContext(ctx).Field.Selections)
	result, err := r.Svc.Post.Read(ctx, app.PostFilter{Parent: &space, Stage: stage, Kinds: kinds, ResponseKinds: responseKinds, Tags: tags, Labels: labels, Order: ordering}, size, after, app.BootFieldsFrom(ctx).PostSelections, fields)
	if err != nil {
		return nil, err
	}
	return postConnection(result.Page, fields.OrderOnly)
}

func (r *Resolver) Post() generated.PostResolver { return &postResolver{r} }

type postResolver struct{ *Resolver }

func (r *postResolver) Responses(ctx context.Context, obj *model.Post, _ *int, _ *string, _ *uuid.UUID, _ *uuid.UUID, _ *bool, _ *model.PostOrder, _ *model.PostResponseChannel) (*model.PostConnection, error) {
	field := graphql.GetFieldContext(ctx).Field
	selectionKey, err := postSelectionKey(field.Alias, field.ArgumentMap(graphql.GetOperationContext(ctx).Variables))
	if err != nil {
		return nil, err
	}
	key := obj.ID.String() + "/" + selectionKey
	header := obj.Document[obj.ID]
	if header == nil || !header.Has("READ") {
		return nil, domain.ErrForbidden
	}
	page := header.ResponsePages[key]
	if page == nil && header.Post != nil {
		page = header.Post.Responses[key]
	}
	if page == nil {
		return nil, domain.ErrUnavailable
	}
	return postConnection(page, false)
}

func (r *postResolver) ResponseCount(_ context.Context, post *model.Post, channel *model.PostResponseChannel) (int, error) {
	header := post.Document[post.ID]
	if !header.Has("READ") {
		return 0, domain.ErrForbidden
	}
	var kind app.PostResponseChannel
	if channel != nil {
		kind = app.PostResponseChannel(*channel)
	}
	if header.Post != nil {
		return header.Post.ResponseCounts.Count(kind, post.ContentKind), nil
	}
	return header.Details.ResponseCounts.Count(kind, post.ContentKind), nil
}

func postConnection(page *app.PostPage, orderOnly bool) (*model.PostConnection, error) {
	total := page.Total
	result := &model.PostConnection{TotalCount: &total, Edges: []model.PostEdge{}, PageInfo: &model.PageInfo{HasNextPage: page.HasNext, HasPreviousPage: page.HasPrevious}}
	if page.TagCounts != nil {
		result.TagCounts = make([]model.TagCount, 0, len(page.TagCounts))
		for _, x := range page.TagCounts {
			result.TagCounts = append(result.TagCounts, model.TagCount{Tag: x.Tag, Count: x.Count})
		}
	}
	for i, post := range page.Rows {
		if orderOnly {
			result.Edges = append(result.Edges, model.PostEdge{Node: &model.Post{ID: post.ID, SortOrder: post.SortOrder}, Cursor: page.Cursors[i]})
			continue
		}
		node, err := bootPost(page.Headers[post.ID], page.Headers)
		if err != nil {
			return nil, err
		}
		result.Edges = append(result.Edges, model.PostEdge{Node: node, Cursor: page.Cursors[i]})
	}
	if len(result.Edges) > 0 {
		result.PageInfo.StartCursor = &result.Edges[0].Cursor
		result.PageInfo.EndCursor = &result.Edges[len(result.Edges)-1].Cursor
	}
	return result, nil
}

func bootPost(header *app.NodeHeader, headers app.BootDocument) (*model.Post, error) {
	if !header.Has("READ") {
		return nil, nil
	}
	address := bootURL(header, headers)
	if header.HeaderOnly {
		return &model.Post{ID: header.ID, EntityType: header.Type, Handle: *header.Handle, URL: address}, nil
	}
	if header.Post == nil { // a post as the shared reader answers it (a template's starter callouts): its card values
		return bootPostCard(header, headers, address)
	}
	post := header.Post
	var space *model.Space
	if post.Space != uuid.Nil { // a post outside every Space (a forum discussion) has no Space to require
		container := headers[post.Space]
		if !container.Has("READ") {
			return nil, domain.ErrNotFound
		}
		space = bootSpace(container, headers)
	}
	has := func(field string) bool { return slices.Contains(post.Privileges, app.PostCanPrivilege(field)) }
	result := &model.Post{ID: post.ID, EntityType: "post", Handle: *header.Handle, URL: address, About: bootAbout(header), Tags: orEmpty(header.Tags), Links: bootLinks(post.Links), SortOrder: post.SortOrder, Status: model.PostStatus(strings.ToUpper(post.Status)), AvailableEvents: orEmpty(post.Events), PublishedAt: post.PublishedAt, CreatedAt: post.CreatedAt, UpdatedAt: post.UpdatedAt, ContentKind: post.ContentKind, ResponseKind: post.ResponseKind, ResponsePolicy: post.ResponsePolicy, ResponseDefaults: post.ResponseDefaults, ResponseCount: post.ResponseCount, CommentsEnabled: post.CommentsEnabled, Space: space, Document: headers,
		Can: &model.PostCan{Privileges: post.Privileges, Read: has("read"), Update: has("update"), Delete: has("delete"), Respond: has("respond"), React: has("react"), Vote: has("vote"), Move: has("move"), MoveTask: has("moveTask"), Publish: has("publish"), Share: has("share"), ManageColumns: has("manageColumns")}}
	result.Can.ReadAllResponses = header.Details.ReadFieldVerdicts["can.readAllResponses"]
	if post.ContentKind == "form" || header.Details.FramingKind == "form" {
		if header.Details.ResponsePolicy != nil || post.ContentKind == "form" {
			result.ResponsePolicy = header.Details.ResponsePolicy
		}
		result.Can.ModerateResponses = header.Details.ReadFieldVerdicts["can.moderateResponses"]
	}
	result.AllowedResponseTypes = []string{}
	if header.CanReadField("allowedResponseTypes") {
		result.AllowedResponseTypes = orEmpty(post.AllowedResponseTypes)
	}
	result.Reactions = projectPostReactions(post.Reactions, headers)
	if post.Stage != nil {
		result.Stage = &model.Stage{ID: post.Stage.ID, Name: post.Stage.Name}
	}
	result.Author = postActorReference(header, headers, "author")
	result.PublishedBy = postActorReference(header, headers, "publishedBy")
	result.Room = postCommentsRoom(header, headers)
	_, roomSelected := header.Details.SelectedReferences["room"]
	result.Can.Comment = roomSelected && header.Details.ReadFieldVerdicts["can.comment"]
	var err error
	if id := header.Details.ParentPostID; id != nil { // answered on its own READ, else null
		if result.ParentPost, err = bootPost(headers[*id], headers); err != nil {
			return nil, err
		}
	}
	result.Content, err = postNodeContent(header, headers)
	return result, err
}

func postActorReference(source *app.NodeHeader, headers app.BootDocument, field string) model.Actor {
	if !source.CanReadField(field) {
		return nil
	}
	return postActor(headers, source.Details.SelectedReferences[field])
}

func postActor(headers app.BootDocument, id *uuid.UUID) model.Actor {
	if id == nil {
		return nil
	}
	header := headers.Actor(*id)
	if header == nil || !header.Has("READ_META") && !header.OwnIdentity {
		return nil
	}
	return bootActor(header, headers)
}

func (r *mutationResolver) SetPostPublisher(ctx context.Context, id uuid.UUID, publishedBy *uuid.UUID, publishedAt *time.Time) (*model.Post, error) {
	if err := mounted(r.Svc.Post); err != nil {
		return nil, err
	}
	if err := r.Svc.Post.SetPublisher(ctx, id, publishedBy, publishedAt); err != nil {
		return nil, err
	}
	return (&queryResolver{r.Resolver}).Post(ctx, id)
}

func (r *mutationResolver) SetPostStatus(ctx context.Context, id uuid.UUID, event string, notify *bool) (*model.Post, error) {
	if err := mounted(r.Svc.Post); err != nil {
		return nil, err
	}
	if err := r.Svc.Post.SetStatus(ctx, id, event, notify); err != nil {
		return nil, err
	}
	return (&queryResolver{r.Resolver}).Post(ctx, id)
}

func (r *mutationResolver) UpdatePost(ctx context.Context, id uuid.UUID, about *model.UpdateAboutInput, tags []string, settings, content, responsePolicy, responseDefaults any, commentsEnabled *bool) (*model.BlueprintResult, error) {
	if err := mounted(r.Svc.Post); err != nil {
		return nil, err
	}
	input := app.UpdatePostInput{Tags: tags, CommentsEnabled: commentsEnabled}
	for _, field := range []struct {
		value  any
		target *map[string]any
	}{{settings, &input.Settings}, {content, &input.Content}, {responsePolicy, &input.ResponsePolicy}, {responseDefaults, &input.ResponseDefaults}} {
		value, err := inputObject(field.value)
		if err != nil {
			return nil, err
		}
		*field.target = value
	}
	var err error
	if input.Profile, err = profilePatch(about); err != nil {
		return nil, err
	}
	if input.Facets, err = aboutFacets(about); err != nil {
		return nil, err
	}
	if err := r.Svc.Post.Update(ctx, id, input); err != nil {
		return nil, err
	}
	return r.blueprintResult(ctx, &app.CopyResult{Root: id})
}

func postSelectionKey(alias string, args map[string]any) (string, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return "", fmt.Errorf("encode response selection: %w", err)
	}
	return alias + ":" + string(raw), nil
}

func postSelections(ctx context.Context, fields []graphql.CollectedField) ([]app.PostSelection, error) {
	result := []app.PostSelection{}
	oc := graphql.GetOperationContext(ctx)
	for _, field := range fields {
		children, err := postSelections(ctx, graphql.CollectFields(oc, field.Selections, nil))
		if err != nil {
			return nil, err
		}
		if field.Name != "responses" {
			result = append(result, children...)
			continue
		}
		args := field.ArgumentMap(oc.Variables)
		selection, err := postSelectionArguments(args)
		if err != nil {
			return nil, err
		}
		selection.Key, err = postSelectionKey(field.Alias, args)
		if err != nil {
			return nil, err
		}
		selection.Children = children
		result = append(result, selection)
	}
	return result, nil
}

func postSelectionArguments(args map[string]any) (app.PostSelection, error) {
	selection := app.PostSelection{First: 3, Filter: app.PostFilter{Order: "MANUAL"}}
	if value := args["first"]; value != nil {
		parsed, err := graphql.UnmarshalInt(value)
		if err != nil {
			return selection, fmt.Errorf("responses first: %w: %w", domain.ErrInvalid, err)
		}
		selection.First = parsed
	}
	if value := args["after"]; value != nil {
		parsed, err := graphql.UnmarshalString(value)
		if err != nil {
			return selection, fmt.Errorf("responses after: %w: %w", domain.ErrInvalid, err)
		}
		selection.After = &parsed
	}
	if value := args["order"]; value != nil {
		var parsed model.PostOrder
		if err := parsed.UnmarshalGQL(value); err != nil {
			return selection, fmt.Errorf("responses order: %w: %w", domain.ErrInvalid, err)
		}
		selection.Filter.Order = string(parsed)
	}
	if value := args["channel"]; value != nil {
		var parsed model.PostResponseChannel
		if err := parsed.UnmarshalGQL(value); err != nil {
			return selection, fmt.Errorf("responses channel: %w: %w", domain.ErrInvalid, err)
		}
		selection.Filter.Channel = app.PostResponseChannel(parsed)
	}
	if value := args["mine"]; value != nil {
		parsed, err := graphql.UnmarshalBoolean(value)
		if err != nil {
			return selection, fmt.Errorf("responses mine: %w: %w", domain.ErrInvalid, err)
		}
		selection.Filter.Mine = parsed
	}
	if value := args["stage"]; value != nil {
		parsed, err := model.UnmarshalUUID(value)
		if err != nil {
			return selection, fmt.Errorf("responses stage: %w: %w", domain.ErrInvalid, err)
		}
		selection.Filter.Stage = &parsed
	}
	if value := args["lane"]; value != nil {
		parsed, err := model.UnmarshalUUID(value)
		if err != nil {
			return selection, fmt.Errorf("responses lane: %w: %w", domain.ErrInvalid, err)
		}
		selection.Filter.Labels = []uuid.UUID{parsed}
	}
	return selection, nil
}

func (r *postResolver) Space(_ context.Context, obj *model.Post) (*model.Space, error) {
	if obj.Space != nil {
		return obj.Space, nil
	}
	for header := obj.Document[obj.ID]; header != nil && header.ParentID != nil && *header.ParentID != header.ID; {
		header = obj.Document[*header.ParentID]
		if header == nil {
			break
		}
		switch header.Type {
		case "space":
			if header.Has("READ") {
				return bootSpace(header, obj.Document), nil
			}
			return nil, domain.ErrNotFound
		case "forum_category":
			return nil, nil // a forum post has no containing space
		}
	}
	return nil, domain.ErrUnavailable
}

// bootPostCard maps a post the shared statement answered: its card and the face values its tier allowed.
func bootPostCard(header *app.NodeHeader, headers app.BootDocument, address *string) (*model.Post, error) {
	result := &model.Post{ID: header.ID, EntityType: header.Type, URL: address, About: bootAbout(header), Tags: orEmpty(header.Tags),
		Can: &model.PostCan{Header: header}, Document: headers}
	if header.Handle != nil {
		result.Handle = *header.Handle
	}
	if header.Details.ContentKind != nil {
		result.ContentKind = *header.Details.ContentKind
	}
	if header.PostExtras != nil {
		result.Reactions = projectPostReactions(header.PostExtras.Reactions, headers)
	}
	if header.SortOrder != nil {
		result.SortOrder = int(*header.SortOrder)
	}
	if stage := header.Details.Stage; stage != nil {
		result.Stage = &model.Stage{ID: stage.ID, Name: stage.Name}
	}
	result.ResponseKind, result.ResponsePolicy, result.ResponseDefaults = header.Details.ResponseKind, header.Details.ResponsePolicy, header.Details.ResponseDefaults
	result.AllowedResponseTypes = orEmpty(header.Details.AllowedResponseTypes)
	result.Links = bootLinks(header.Details.Links)
	if header.Details.CommentsEnabled != nil {
		result.CommentsEnabled = *header.Details.CommentsEnabled
	}
	postFace(result, header, headers)
	content, err := postNodeContent(header, headers)
	if err != nil {
		return nil, err
	}
	result.Content = content
	if id := header.Details.ParentPostID; id != nil {
		parent, err := bootPost(headers[*id], headers) // answered on its own READ, else null
		if err != nil {
			return nil, err
		}
		result.ParentPost = parent
	}
	return result, nil
}

func postNodeContent(header *app.NodeHeader, headers app.BootDocument) (model.PostContent, error) {
	content, err := postContent(header.Details.Content, headers)
	if event, ok := content.(*model.EventContent); ok {
		event.CalendarLinks = append(event.CalendarLinks, model.CalendarLink{Provider: "ics", URL: app.CalendarICSPath(header.ID)})
	}
	return content, err
}

// postContent maps a post's content arm; an arm without its stored values answers null, except a
// form response, whose missing answers are an error.
func postContent(content any, headers app.BootDocument) (model.PostContent, error) {
	switch value := content.(type) {
	case app.PostContentDocument:
		// an unreadable or missing content document makes the content null.
		header := headers[uuid.UUID(value)]
		if !header.Has("READ") {
			return nil, nil
		}
		document, err := bootDocument(header, headers)
		if err != nil || document == nil {
			return nil, err
		}
		return &model.DocumentContent{Document: document}, nil
	case app.ActorLink:
		return &model.LinkContent{Link: &bootLinks([]app.ActorLink{value})[0]}, nil
	case []app.PostGalleryItem:
		gallery := &model.GalleryContent{Images: make([]model.FileRef, len(value))}
		for i, image := range value {
			gallery.Images[i] = model.FileRef{File: &model.File{ID: image.ID, URL: "/api/files/" + image.ID.String(), Mime: image.Mime, Size: image.Size}, Alt: image.Alt}
		}
		return gallery, nil
	case app.PollDocument:
		return pollContent(value, headers), nil
	case app.PostContributorsContent:
		return contributorContent(value, headers)
	case app.PostSpacesContent:
		return spacesContent(value, headers), nil
	case app.PostFormContent:
		return &model.FormContent{Questions: value.Questions, ResponseCount: value.ResponseCount, MyResponseCount: value.MyCount}, nil
	case app.PostFormResponseContent:
		if value.Answers == nil {
			return nil, fmt.Errorf("form response without core.form_answers: %w", domain.ErrUnavailable)
		}
		return &model.FormResponseContent{Answers: value.Answers}, nil
	case app.EventDocument:
		return eventContent(value)
	}
	return nil, nil
}

func contributorContent(value app.PostContributorsContent, headers app.BootDocument) (*model.ContributorsContent, error) {
	result := &model.ContributorsContent{Settings: value.Settings, SelectedIds: value.SelectedIDs}
	if value.Entries != nil {
		result.Contributors = make([]model.Actor, 0, len(value.Entries))
		result.ContributorDetails = make([]model.ContributorDetail, 0, len(value.Entries))
		for _, entry := range value.Entries {
			var actor model.Actor
			if value.ReferencesOnly {
				// The roster has already admitted READ_META on this actor. Its typed identity needs no face read.
				switch concreteActor(entry.ActorType, "") {
				case "User":
					actor = &model.User{ID: entry.ActorID, ActorType: entry.ActorType, EntityType: entry.ActorType}
				case "Organization":
					actor = &model.Organization{ID: entry.ActorID, ActorType: entry.ActorType, EntityType: entry.ActorType}
				case "Agent":
					actor = &model.Agent{ID: entry.ActorID, ActorType: entry.ActorType, EntityType: entry.ActorType}
				default:
					actor = &model.GenericActor{ID: entry.ActorID, ActorType: entry.ActorType, EntityType: entry.ActorType}
				}
			} else {
				actor = membershipVisibleActor(headers.Actor(entry.ActorID), headers)
			}
			if actor == nil {
				return nil, domain.ErrForbidden
			}
			result.Contributors = append(result.Contributors, actor)
			result.ContributorDetails = append(result.ContributorDetails, contributorDetail(entry, actor))
		}
	}
	if value.Counts != nil {
		result.Counts = make([]model.TypeCount, len(value.Counts))
		for i, count := range value.Counts {
			result.Counts[i] = model.TypeCount{Type: count.Type, Count: count.Count}
		}
	}
	return result, nil
}

func contributorDetail(entry app.PostContributor, actor model.Actor) model.ContributorDetail {
	role := "member"
	if entry.Lead {
		role = "lead"
	}
	if organization, ok := actor.(*model.Organization); ok && organization.Website != nil {
		card := *organization
		card.Website = nil
		trimmed := strings.TrimSpace(*organization.Website)
		if parsed, err := url.Parse(trimmed); err == nil && parsed.Hostname() != "" && (parsed.Scheme == "http" || parsed.Scheme == "https") {
			card.Website = &trimmed
		}
		actor = &card
	}
	return model.ContributorDetail{Actor: actor, ActorType: entry.ActorType, RoleLabel: role, JoinedDate: entry.JoinedDate}
}

func (r *Resolver) ContributorsContent() generated.ContributorsContentResolver {
	return &contributorsContentResolver{}
}

type contributorsContentResolver struct{}

func (*contributorsContentResolver) ContributorDetails(_ context.Context, content *model.ContributorsContent, actorType *string) ([]model.ContributorDetail, error) {
	if actorType == nil || content.ContributorDetails == nil {
		return content.ContributorDetails, nil
	}
	details := make([]model.ContributorDetail, 0, len(content.ContributorDetails))
	for _, detail := range content.ContributorDetails {
		if detail.ActorType == *actorType {
			details = append(details, detail)
		}
	}
	return details, nil
}

// spacesContent maps a spaces post's admitted spaces from the faces the read placed.
func spacesContent(value app.PostSpacesContent, headers app.BootDocument) *model.SpacesContent {
	spaces := &model.SpacesContent{Settings: value.Settings, SelectedIds: value.SelectedIDs, Spaces: make([]model.Space, 0, len(value.Spaces)), HasHiddenSpaces: value.HasHiddenSpaces}
	for _, id := range value.Spaces {
		if header := headers[id]; header != nil && header.Type == "space" {
			spaces.Spaces = append(spaces.Spaces, *bootSpace(header, headers))
		}
	}
	return spaces
}

// eventContent maps the schedule and external calendar links.
func eventContent(event app.EventDocument) (*model.EventContent, error) {
	calendar, err := event.Calendar()
	if err != nil {
		return nil, err
	}
	first, last, err := event.Days()
	if err != nil {
		return nil, err
	}
	result := &model.EventContent{StartsAt: event.StartsAt, EndsAt: event.EndsAt, StartsOn: first, AllDay: first != nil,
		Timezone: event.Timezone, Location: event.Location, Type: event.Type, RollUp: event.RollUp}
	if event.EndsOn != nil {
		result.EndsOn = last
	}
	for _, link := range app.CalendarLinks(calendar) {
		result.CalendarLinks = append(result.CalendarLinks, model.CalendarLink{Provider: link.Provider, URL: link.URL})
	}
	return result, nil
}

// pollContent applies legacy's visibility matrix (app.PollResults) to the reader's view of a poll.
func pollContent(poll app.PollDocument, headers app.BootDocument) *model.PollContent {
	total, results := app.PollResults(poll)
	result := &model.PollContent{Question: poll.Question, Status: model.PollStatus(strings.ToUpper(poll.Status)), Deadline: poll.Deadline,
		TotalVotes: total, MyVotes: poll.MyVotes, Options: make([]model.PollOption, len(results))}
	if len(poll.Settings) > 0 {
		result.Settings = poll.Settings
	}
	if result.MyVotes == nil {
		result.MyVotes = []uuid.UUID{}
	}
	for i, option := range results {
		result.Options[i] = model.PollOption{ID: option.ID, Value: option.Value, SortOrder: option.SortOrder, Votes: option.Count,
			Percentage: option.Percentage, Mine: option.Mine}
		if option.Voters != nil {
			voters := []model.Actor{}
			for _, id := range option.Voters {
				if actor := postActor(headers, &id); actor != nil {
					voters = append(voters, actor)
				}
			}
			result.Options[i].Voters = voters
		}
	}
	return result
}

func postCommentsRoom(header *app.NodeHeader, headers app.BootDocument) *model.Room {
	id := header.Details.SelectedReferences["room"]
	if id == nil || !header.CanReadField("room") || !headers[*id].Has("READ") {
		return nil
	}
	return bootWalkedRoom(headers[*id])
}

// postFace maps the lifecycle, authorship, response count and comments room from the shared page.
func postFace(result *model.Post, header *app.NodeHeader, headers app.BootDocument) {
	d := header.Details
	result.Room = postCommentsRoom(header, headers)
	if d.PostStatus != nil {
		result.Status = model.PostStatus(strings.ToUpper(*d.PostStatus))
	}
	result.AvailableEvents, result.PublishedAt, result.CreatedAt = orEmpty(d.AvailableEvents), d.PublishedAt, header.CreatedAt
	result.Author = postActorReference(header, headers, "author")
	result.PublishedBy = postActorReference(header, headers, "publishedBy")
	if d.UpdatedAt != nil {
		result.UpdatedAt = *d.UpdatedAt
	}
	if d.ResponseCount != nil {
		result.ResponseCount = *d.ResponseCount
	}
}

func (r *mutationResolver) React(ctx context.Context, post uuid.UUID, emoji *string) (*model.Post, error) {
	if err := r.Svc.Post.React(ctx, post, emoji); err != nil {
		return nil, err
	}
	return (&queryResolver{r.Resolver}).Post(ctx, post)
}

func (r *mutationResolver) Vote(ctx context.Context, post uuid.UUID, options []uuid.UUID) (*model.Post, error) {
	if err := r.Svc.Post.Vote(ctx, post, options); err != nil {
		return nil, err
	}
	return (&queryResolver{r.Resolver}).Post(ctx, post)
}

func (r *mutationResolver) AddPollOption(ctx context.Context, post uuid.UUID, value string) (*model.Post, error) {
	if err := r.Svc.Post.AddPollOption(ctx, post, value); err != nil {
		return nil, err
	}
	return (&queryResolver{r.Resolver}).Post(ctx, post)
}

func (r *mutationResolver) UpdatePollOptions(ctx context.Context, post uuid.UUID, options []model.PollOptionInput) (*model.Post, error) {
	input := make([]app.PollOptionWrite, len(options))
	for i, option := range options {
		input[i] = app.PollOptionWrite{ID: option.ID, Value: option.Value, SortOrder: option.SortOrder}
	}
	if err := r.Svc.Post.UpdatePollOptions(ctx, post, input); err != nil {
		return nil, err
	}
	return (&queryResolver{r.Resolver}).Post(ctx, post)
}

func (r *mutationResolver) SetPollStatus(ctx context.Context, post uuid.UUID, event string) (*model.Post, error) {
	if err := r.Svc.Post.SetPollStatus(ctx, post, event); err != nil {
		return nil, err
	}
	return (&queryResolver{r.Resolver}).Post(ctx, post)
}

func (r *mutationResolver) CreatePost(ctx context.Context, in model.CreatePostInput) (*model.BlueprintResult, error) {
	blueprint, err := json.Marshal(in.Blueprint)
	if err != nil {
		return nil, domain.ErrInvalid
	}
	result, err := r.Svc.Post.CreatePost(ctx, app.CreatePostInput{
		Parent: in.Parent, Stage: in.Stage, Handle: in.Handle, Blueprint: blueprint, Template: in.Template, Publish: in.Publish, Notify: in.Notify,
	})
	if err != nil {
		return nil, err
	}
	return r.blueprintResult(ctx, result)
}

func (r *mutationResolver) SetEvent(ctx context.Context, id uuid.UUID, in model.EventInput) (*model.Post, error) {
	event := app.EventWrite{StartsAt: in.StartsAt, EndsAt: in.EndsAt, Timezone: in.Timezone, AllDay: in.AllDay,
		Location: in.Location, Type: in.Type, RollUp: in.RollUp}
	if in.StartsOn != nil {
		day := in.StartsOn.Format(time.DateOnly)
		event.StartsOn = &day
	}
	if in.EndsOn != nil {
		day := in.EndsOn.Format(time.DateOnly)
		event.EndsOn = &day
	}
	if err := r.Svc.Post.SetEvent(ctx, id, event); err != nil {
		return nil, err
	}
	return (&queryResolver{r.Resolver}).Post(ctx, id)
}

func (r *mutationResolver) DeletePost(ctx context.Context, id uuid.UUID) (*model.DeleteResult, error) {
	parent, err := r.Svc.Post.Delete(ctx, id)
	if err != nil {
		return nil, err
	}
	result := &model.DeleteResult{DeletedID: id}
	for _, field := range graphql.CollectFieldsCtx(ctx, nil) {
		if field.Name == "parent" {
			operation := graphql.GetOperationContext(ctx)
			n, headers, err := r.Svc.Boot.Node(ctx, parent, nodeSelection(operation, field.Selections))
			if err != nil {
				return nil, err
			}
			result.Parent, err = boundedNode(operation, n, headers, field.Selections)
			return result, err
		}
	}
	return result, nil
}

func (r *mutationResolver) MovePost(ctx context.Context, id uuid.UUID, parent, stage *uuid.UUID) (*model.MovePostResult, error) {
	type projection struct {
		fields    []ast.SelectionSet
		responses []app.PostSelection
	}
	selections := map[string]projection{}
	for _, field := range graphql.CollectFieldsCtx(ctx, nil) {
		selected := selections[field.Name]
		if field.Name == "post" || field.Name == "fromParent" {
			// Parse response arguments in their original GraphQL selection scope.
			responses, err := postSelections(ctx, graphql.CollectFields(graphql.GetOperationContext(ctx), field.Selections, nil))
			if err != nil {
				return nil, err
			}
			selected.responses = append(selected.responses, responses...)
			selected.fields = append(selected.fields, field.Selections)
		}
		selections[field.Name] = selected
	}
	_, from := selections["from"]
	_, to := selections["to"]
	move, err := r.Svc.Post.Move(ctx, id, parent, stage, app.PostMoveFields{From: from, To: to})
	if err != nil {
		return nil, err
	}
	project := func(s *app.PostStage) *model.Stage {
		if s == nil {
			return nil
		}
		return &model.Stage{ID: s.ID, Name: s.Name, Description: s.Description, SortOrder: s.SortOrder}
	}
	result := &model.MovePostResult{From: project(move.From), To: project(move.To)}
	query := &queryResolver{r.Resolver}
	operation := graphql.GetOperationContext(ctx)
	for _, read := range []struct {
		name   string
		id     *uuid.UUID
		result **model.Post
	}{{"post", &id, &result.Post}, {"fromParent", move.FromParent, &result.FromParent}} {
		selection, selected := selections[read.name]
		if !selected || read.id == nil {
			continue
		}
		*read.result, err = query.readPost(ctx, *read.id, nil, selection.responses, postReadFields(operation, false, selection.fields...))
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (r *mutationResolver) ReorderPosts(ctx context.Context, in model.ReorderInput) (model.Node, error) {
	owner, err := r.Svc.Post.ReorderPosts(ctx, in.Parent, in.Ids)
	if err != nil {
		return nil, err
	}
	return r.rereadNode(ctx, owner)
}

func selectedPostReadFields(ctx context.Context, allowOrderOnly bool) app.PostReadFields {
	if root := graphql.GetFieldContext(ctx); root != nil {
		return postReadFields(graphql.GetOperationContext(ctx), allowOrderOnly, root.Field.Selections)
	}
	return app.PostReadFields{Selected: []string{}}
}

func postReadFields(operation *graphql.OperationContext, allowOrderOnly bool, parts ...ast.SelectionSet) app.PostReadFields {
	collected := collectParts(operation, parts, nil)
	fields := collectPostReadFields(operation, collected)
	fields.OrderOnly = allowOrderOnly && !slices.ContainsFunc(fields.Selected, func(name string) bool {
		return name != "id" && name != "sortOrder" && name != "__typename"
	})
	if !fields.OrderOnly {
		selectPostHeaders(operation, collected, &fields)
	}
	return fields
}

func selectPostHeaders(operation *graphql.OperationContext, collected []graphql.CollectedField, fields *app.PostReadFields) {
	posts := postHeaderFields(operation, collected)
	selection := spaceSelectionOf(operation, func([]string) []graphql.CollectedField { return posts })
	selection.Can = slices.DeleteFunc(selection.Can, func(field string) bool { return field == app.PostPrivilegeSet })
	selection.Parents = selection.Parents || fields.Content
	fields.HeaderSelection = &selection
}

func selectCardResponses(ctx context.Context, parts []ast.SelectionSet, selection *app.SpaceSelection) error {
	operation := graphql.GetOperationContext(ctx)
	var requests []graphql.CollectedField
	for _, field := range collectParts(operation, parts, []string{"Node", "Post"}) {
		if field.Name == "responses" && field.ObjectDefinition != nil && field.ObjectDefinition.Name == "Post" {
			requests = append(requests, field)
		}
	}
	if len(requests) == 0 {
		return nil
	}
	var err error
	selection.PostResponses, err = postSelections(ctx, requests)
	if err != nil {
		return err
	}
	selection.ResponseFields = collectPostReadFields(operation, requests)
	selectPostHeaders(operation, requests, &selection.ResponseFields)
	return nil
}

// postHeaderFields are the fields declared on Post anywhere in the collected fields, as collected.
func postHeaderFields(operation *graphql.OperationContext, collected []graphql.CollectedField) []graphql.CollectedField {
	var posts []graphql.CollectedField
	for _, field := range collected {
		if field.ObjectDefinition != nil && field.ObjectDefinition.Name == "Post" {
			posts = append(posts, field)
		}
		posts = append(posts, postHeaderFields(operation, graphql.CollectFields(operation, field.Selections, nil))...)
	}
	return posts
}

var postContentReadFields = map[string]map[string]string{
	"ContributorsContent": {"contributors": "contributors", "contributorDetails": "contributors", "counts": "counts", "selectedIds": "selectedIds"},
	"SpacesContent":       {"selectedIds": "selectedIds"},
}

func collectPostReadFields(op *graphql.OperationContext, collected []graphql.CollectedField) app.PostReadFields {
	const taskContext, parentContext = "task", "parentPost"
	fields := map[string][]string{"Post": {}, taskContext: {}}
	var contributors contributorSelection
	var spaces []ast.SelectionSet
	var collect func([]graphql.CollectedField, string)
	collect = func(collected []graphql.CollectedField, postContext string) {
		for _, field := range collected {
			if field.Name == "offers" {
				fields["Document"] = appendSelectionField(fields["Document"], "docType")
				continue
			}
			if field.ObjectDefinition == nil {
				continue
			}
			kind := field.ObjectDefinition.Name
			switch kind {
			case "Post":
				kind = postContext
			case "PostCan":
				kind = postContext + "Can"
			}
			if projected := postContentReadFields[kind][field.Name]; projected != "" {
				fields[postContext] = appendSelectionField(fields[postContext], projected)
			}
			switch field.Name {
			case "framingKind", "framing":
				fields[postContext] = appendSelectionField(fields[postContext], field.Name)
			}
			fields[kind] = append(fields[kind], field.Name)
			childContext := postContext
			switch field.Name {
			case "content", "framing":
				contributors.collect(op, field.Selections)
				spaces = append(spaces, contentArmSelection(op, "SpacesContent", "spaces", field.Selections)...)
			case "parentPost":
				childContext = parentContext
			case "tasks":
				childContext = taskContext
			}
			collect(graphql.CollectFields(op, field.Selections, nil), childContext)
		}
	}
	collect(collected, "Post")
	post, task, parent := fields["Post"], fields[taskContext], fields[parentContext]
	board := fields["TaskBoardContent"]
	poll, options := fields["PollContent"], fields["PollOption"]
	react := fields["ReactionSummary"]

	contains := func(name string) bool {
		return slices.ContainsFunc([][]string{post, task, parent}, func(fields []string) bool {
			return slices.Contains(fields, name)
		})
	}
	contributorFaces := slices.ContainsFunc(collectParts(op, contributors.actors, actorTypes), func(field graphql.CollectedField) bool {
		return !slices.Contains([]string{"id", "__typename", "actorType", "entityType"}, field.Name)
	})
	return app.PostReadFields{
		Selected: post, TaskSelected: task, ParentSelected: parent, DocumentFields: fields["Document"],
		ContributorRefsOnly: !contributorFaces, ContributorRelations: platformSelection(op, contributors.actors...),
		ContributorTypes: contributors.typeFilter(),
		PostCan:          slices.Concat(fields["PostCan"], fields[parentContext+"Can"]),
		TaskCan:          fields[taskContext+"Can"],
		DocumentCan:      fields["DocumentCan"], Issuers: slices.Contains(fields["Attestation"], "issuer"),
		Payloads: slices.Contains(fields["Attestation"], "payloadFile"),
		Content:  contains("content"), Rooms: contains("room"), Reactions: contains("reactions"),
		Columns: contains("columns") || contains("columnPolicy") || slices.Contains(board, "columns"),
		Tasks:   slices.Contains(board, "tasks"), Reactors: slices.Contains(react, "reactors"), ReactionFields: react,
		Spaces:     slices.Contains(fields["SpacesContent"], "spaces"),
		PollVoters: slices.Contains(options, "voters"),
		PollVotes: slices.Contains(poll, "totalVotes") || slices.Contains(poll, "myVotes") ||
			slices.ContainsFunc(options, func(name string) bool {
				return slices.Contains([]string{"votes", "percentage", "voters", "mine"}, name)
			}),
	}
}

func projectPostReactions(state app.PostReactions, headers app.BootDocument) *model.ReactionSummary {
	result := &model.ReactionSummary{Total: state.Total, MyReactionEmoji: state.Mine, Allowed: orEmpty(state.Allowed), Emojis: []string{}}
	for _, tally := range state.ByEmoji {
		result.Emojis = append(result.Emojis, tally.Emoji)
	}
	if state.ReadActors {
		result.Reactors = []model.Reactor{}
		for _, reactor := range state.Actors {
			id := reactor.Actor
			actor := postActor(headers, &id)
			if actor != nil {
				result.Reactors = append(result.Reactors, model.Reactor{Actor: actor, Emoji: reactor.Emoji, At: reactor.At})
			}
		}
	}
	return result
}

func (r *postResolver) Reactions(_ context.Context, post *model.Post) (*model.ReactionSummary, error) {
	if post.Reactions == nil {
		return nil, domain.ErrUnavailable
	}
	return post.Reactions, nil
}

func (r *postResolver) Columns(_ context.Context, post *model.Post) ([]model.Stage, error) {
	columns := []model.Stage{}
	if !kind.PostOwnsColumns(post.ContentKind) {
		return columns, nil
	}
	details := postReadDetails(post)
	if details == nil || details.BoardColumns == nil {
		return nil, domain.ErrUnavailable
	}
	for _, value := range details.BoardColumns.Columns {
		columns = append(columns, model.Stage{ID: value.ID, Name: value.Value, Description: value.Description, SortOrder: int(value.SortOrder)})
	}
	return columns, nil
}

func (r *postResolver) ColumnPolicy(_ context.Context, post *model.Post) (*model.StagePolicy, error) {
	if !kind.PostOwnsColumns(post.ContentKind) {
		return nil, nil
	}
	details := postReadDetails(post)
	if details == nil || details.BoardColumns == nil {
		return nil, domain.ErrUnavailable
	}
	policy := details.BoardColumns.Policy
	return &model.StagePolicy{Min: policy.Min, Max: policy.Max, ProtectedFirst: policy.ProtectedFirst}, nil
}

func (r *postResolver) Content(ctx context.Context, post *model.Post) (model.PostContent, error) {
	if !kind.PostOwnsColumns(post.ContentKind) {
		return post.Content, nil
	}
	header := post.Document[post.ID]
	board := &model.TaskBoardContent{}
	for _, field := range graphql.CollectFieldsCtx(ctx, []string{"TaskBoardContent"}) {
		switch field.Name {
		case "framingKind":
			if !header.CanReadField("framingKind") || header.Details.FramingKind == "" {
				return nil, domain.ErrUnavailable
			}
			board.FramingKind = header.Details.FramingKind
		case "framing":
			board.Framing = post.Content // The post face already applied the field's verdict.
		case "columns":
			columns, err := r.Columns(ctx, post)
			if err != nil {
				return nil, err
			}
			board.Columns = columns
		case "tasks":
			details := postReadDetails(post)
			if details == nil {
				return nil, domain.ErrUnavailable
			}
			board.Tasks = []model.Post{}
			for _, task := range details.BoardTasks {
				if task.ReferenceOnly {
					board.Tasks = append(board.Tasks, model.Post{ID: task.ID})
					continue
				}
				node, err := bootPost(post.Document[task.ID], post.Document)
				if err != nil {
					return nil, err
				}
				if node != nil {
					board.Tasks = append(board.Tasks, *node)
				}
			}
		}
	}
	return board, nil
}

func postReadDetails(post *model.Post) *app.PostDocument {
	if header := post.Document[post.ID]; header != nil {
		if header.Post != nil {
			return header.Post
		}
		return header.PostExtras
	}
	return nil
}
