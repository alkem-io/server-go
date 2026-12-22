package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func forumPageOnly(q app.SubtreeQuery) bool {
	switch {
	case q.Root == uuid.Nil, !q.IncludeRoot, q.RequireRoot, q.MaxDepth != 0, q.ListFirst <= 0,
		q.List != nil, q.Keyed, q.Viewer, q.MetaOnly, q.WelcomeOnly, q.Handles != nil, q.KindTypes != nil,
		len(q.Actors)+len(q.IDs)+len(q.StopAt)+len(q.Types)+len(q.Kinds) != 0:
		return false
	}
	s := q.Selection
	return forumSelectionOnly(s) && len(s.ChildDepths) != 0
}

func forumSelectionOnly(s app.SpaceSelection) bool {
	switch {
	case s.Leads, s.Parents, s.Host, s.MembershipStatus, s.ParentMembershipStatus, s.Account, s.AccountID,
		s.Platform, s.PlatformFields != nil, s.TemplateDocuments != nil, s.Total, len(s.SummaryFields) != 0,
		len(s.OwnerAccounts)+len(s.Facets)+len(s.ProjectedFacets)+len(s.MembershipRequestFields) != 0:
		return false
	}
	for kind, depth := range s.ChildDepths {
		switch kind {
		case "forum":
			if depth >= 1 && depth <= 2 {
				continue
			}
		case "forum_category":
			if depth == 1 {
				continue
			}
		}
		return false
	}
	return fieldsCovered(s.Fields, "id", "__typename", "entityType", "can", "categories", "handle", "archived",
		"posts", "url", "createdAt", "about", "displayName", "author") &&
		fieldsCovered(s.ActorFields, "id", "__typename", "entityType", "actorType", "url", "about", "displayName", "facets") &&
		fieldsCovered(s.Can, "__typename", app.ForumPrivilegeSet) &&
		fieldsCovered(s.ReferencePaths, "can.privileges", "about.displayName", "posts.id", "categories.posts") &&
		profileFacetsCovered(s.ActorFields, s.ActorFacets, "avatar") && forumRoomFields(s.CommentRoom)
}

func forumRoomFields(room *app.SpaceSelection) bool {
	if room == nil {
		return true
	}
	return fieldsCovered(room.Fields, "id", "__typename", "entityType", "kind", "messageCount") &&
		fieldsCovered(room.Can, "__typename") && (len(room.SummaryFields) == 0 ||
		len(room.SummaryFields) == 1 && fieldsCovered(room.SummaryFields["room"], "kind", "messageCount"))
}

func (s *Store) readForumPage(ctx context.Context, q app.SubtreeQuery) (*app.SubtreeListing, error) {
	selection := q.Selection
	fields := append(slices.Clone(selection.FieldsWithFaceDependencies()), spaceMapperFields...)
	room := selection.CommentRoom
	if room != nil {
		fields = append(append(fields, "room"), room.Fields...)
	}
	page := s.subtreePageParams(q, fields, nil, nil, 1)
	s.registry.bindPageReferenceSources(fields, &page)
	params := sqlc.ReadForumPageParams{Root: page.Root, ListFirst: page.ListFirst, DepthTypes: page.DepthTypes, Depths: page.Depths,
		Fields: fields, ActorFields: page.ActorFields, Can: page.Can, CommentRooms: room != nil,
		RoomSummary:   room != nil && len(room.SummaryFields["room"]) != 0,
		RefOwnerTypes: page.RefOwnerTypes, RefFields: page.RefFields, RefTables: page.RefTables, RefColumns: page.RefColumns}
	if s.meta != nil {
		params.MetaTiers = s.meta.demand
	}
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (*app.SubtreeListing, error) {
		rows, err := bound.q.ReadForumPage(ctx, params)
		if err != nil {
			return nil, fmt.Errorf("forum page: %w", mapErr(err))
		}
		listing := &app.SubtreeListing{Headers: make(app.BootDocument, len(rows)), Order: "preorder", FiltersValid: true}
		for i := range rows {
			r := &rows[i]
			listing.CursorValid, listing.Ended, listing.RootVisible = r.CursorValid != nil && *r.CursorValid, r.Ended != nil && *r.Ended, r.RootVisible
			if r.ID == nil {
				continue
			}
			if r.Rank != nil {
				listing.Rows = append(listing.Rows, *r.ID)
			}
			header, err := s.forumHeader(r, fields, selection)
			if err != nil {
				return nil, err
			}
			listing.Headers.Place(*r.ID, header)
		}
		return listing, s.markArchivedCategories(listing.Headers)
	})
}

func (s *Store) forumHeader(r *sqlc.ReadForumPageRow, fields []string, selection app.SpaceSelection) (*app.NodeHeader, error) {
	h := &app.NodeHeader{ID: *r.ID, Type: string(r.EntityType.AuthzEntityType), ParentID: r.Link, Privileges: r.Held}
	if r.Ref != nil {
		h.CreatedAt, h.Privileges = *r.CreatedAt, r.Privileges
		actor := *r.Ref == "actor"
		setFaceFields(h, faceFieldsFor(actor, fields, selection.ActorFields), r.AllowedFields, actor)
		setFaceLabels(h, r.AllowedFields, r.Handle, r.DisplayName, nil, r.UrlParts, r.UrlRoot != nil && *r.UrlRoot)
		setSpaceFaceFields(h, r.Status, nil, nil, r.Depth, false)
		h.Details.AvatarLocatorID = r.AvatarLocator
		if actor {
			h.Details.HandlePolicy = r.HandlePolicy
			h.Details.Actor = &app.ActorDetails{Identity: &app.ActorIdentity{}}
		}
		profile := sqlc.Profile{AvatarFileID: r.AvatarFileID, AvatarAlt: r.AvatarAlt}
		if err := s.decodeFaceAbout(h, selection, profile, nil, nil); err != nil {
			return nil, err
		}
	}
	setFaceRoom(h, r.RoomKind, r.RoomMessageCount, nil)
	if r.Author != nil || r.Room != nil {
		h.Details.SelectedReferences = map[string]*uuid.UUID{"author": r.Author, "room": r.Room}
	}
	return h, nil
}

// markArchivedCategories marks each forum category the type's archived_handles option names: the forum leaves such a
// category out of its list, while the category, its discussions and their links stay readable.
func (s *Store) markArchivedCategories(headers app.BootDocument) error {
	raw := s.registry.TypeOption("forum_category", "archived_handles")
	if len(raw) == 0 {
		return nil
	}
	var archived []string
	if err := json.Unmarshal(raw, &archived); err != nil {
		return fmt.Errorf("forum_category archived_handles: %w", err)
	}
	for _, header := range headers {
		header.Archived = header.Type == "forum_category" && header.Handle != nil && slices.Contains(archived, *header.Handle)
	}
	return nil
}
