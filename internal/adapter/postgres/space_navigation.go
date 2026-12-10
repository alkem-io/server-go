package postgres

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func spaceNavigationOnly(q app.SubtreeQuery) bool {
	switch {
	case q.Root == uuid.Nil, q.IncludeRoot, q.List != nil, q.Keyed, q.Viewer, q.MetaOnly, q.WelcomeOnly,
		q.Handles != nil, len(q.Actors)+len(q.IDs) != 0, q.ListFirst != 0:
		return false
	}
	if !navigationFields(q.Selection) {
		return false
	}
	if q.Root == entity.PlatformID {
		return !q.RequireRoot && q.MaxDepth == 2 && slices.Equal(q.Types, []string{"space"}) &&
			slices.Equal(q.StopAt, []string{"template"}) && len(q.Kinds) == 0 && q.KindTypes == nil
	}
	return subspaceNavigationWindow(q)
}

func subspaceNavigationWindow(q app.SubtreeQuery) bool {
	return q.RequireRoot && q.MaxDepth == 1 && len(q.StopAt) == 0 && !q.Selection.Parents &&
		slices.Equal(q.Kinds, []string{"updates"}) && q.KindTypes != nil && slices.Equal(*q.KindTypes, []string{"room"}) &&
		len(q.Types) == 2 && slices.Contains(q.Types, "space") && slices.Contains(q.Types, "room")
}

func navigationFields(s app.SpaceSelection) bool {
	switch {
	case s.Host, s.CommentRoom != nil, s.MembershipStatus, s.ParentMembershipStatus, s.Account, s.Platform,
		len(s.OwnerAccounts)+len(s.ProjectedFacets)+len(s.ChildDepths) != 0:
		return false
	}
	room, roomSelected := s.SummaryFields["room"]
	return fieldsCovered(s.Fields, "id", "__typename", "entityType", "handle", "url", "status", "isContentPublic", "tags", "about", "displayName", "tagline",
		"facets", "pinned", "membership", "roles", "can", "leads", "sortOrder", "kind", "messageCount", "depth", "parent") &&
		fieldsCovered(s.ActorFields, "id", "__typename", "entityType", "actorType", "about", "displayName", "tagline", "facets") &&
		fieldsCovered(s.Can, "read", "__typename") && fieldsCovered(s.ReferencePaths, "membership.roles", "can.read", "parent.id") &&
		(len(s.SummaryFields) == 0 || len(s.SummaryFields) == 1 && roomSelected) && fieldsCovered(room, "kind", "messageCount") &&
		profileFacetsCovered(s.Fields, s.Facets, "avatar", "card") && profileFacetsCovered(s.ActorFields, s.ActorFacets, "avatar")
}

func fieldsCovered(selected []string, supported ...string) bool {
	return !slices.ContainsFunc(selected, func(field string) bool { return !slices.Contains(supported, field) })
}

func profileFacetsCovered(fields []string, filters app.FacetFilters, supported ...string) bool {
	return (len(filters) != 0 || !slices.Contains(fields, "facets")) && !slices.ContainsFunc(filters, func(f app.FacetFilter) bool {
		return f.Namespace == nil || *f.Namespace != "profile" || len(f.Names) == 0 || !fieldsCovered(f.Names, supported...)
	})
}

func (s *Store) readSpaceNavigation(ctx context.Context, query app.SubtreeQuery, after *uuid.UUID, first int) (*app.SubtreeListing, error) {
	selection := query.Selection
	fields := append(slices.Clone(selection.FieldsWithFaceDependencies()), spaceMapperFields...)
	params := sqlc.ReadSpaceNavigationParams{Root: &query.Root, After: after, First: int64(first), Fields: fields,
		ActorFields: selection.ActorFields, Can: selection.Can, Leads: selection.Leads, Parents: selection.Parents,
		RoomSummary: len(selection.SummaryFields["room"]) != 0, RequireRoot: query.RequireRoot, MaxDepth: query.MaxDepth,
		Types: query.Types, Kinds: query.Kinds, StopAt: query.StopAt}
	if query.Root == entity.PlatformID {
		// Live navigation skips the branch that holds deleted spaces.
		params.StopAt = append(slices.Clone(params.StopAt), "tombstones")
	}
	if query.KindTypes != nil {
		params.KindTypes = *query.KindTypes
	}
	if s.meta != nil {
		params.MetaTiers = s.meta.demand
	}
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (*app.SubtreeListing, error) {
		rows, err := bound.q.ReadSpaceNavigation(ctx, params)
		if err != nil {
			return nil, fmt.Errorf("space navigation: %w", mapErr(err))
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
			h := &app.NodeHeader{ID: *r.ID, Type: string(r.EntityType.AuthzEntityType), ParentID: r.Link, Privileges: r.Held}
			if r.Ref != nil {
				h.CreatedAt, h.Privileges = *r.CreatedAt, r.Privileges
				actor := *r.Ref == "actor"
				setFaceFields(h, faceFieldsFor(actor, fields, selection.ActorFields), r.AllowedFields, actor)
				setFaceCan(h, r.CanKnown, r.CanTrue)
				setFaceLabels(h, r.AllowedFields, r.Handle, r.DisplayName, r.Tagline, r.UrlParts, r.UrlRoot != nil && *r.UrlRoot)
				setSpaceFaceFields(h, r.Status, r.Pinned, r.SortOrder, r.Depth, r.IsContentPublic != nil && *r.IsContentPublic)
				setFaceTags(h, r.AllowedFields, r.Tags)
				h.Details.LeadIDs, h.Details.Roles = r.LeadIds, r.OwnRoles
				if actor {
					h.Details.Actor = &app.ActorDetails{Identity: &app.ActorIdentity{}}
				}
				profile := sqlc.Profile{AvatarFileID: r.AvatarFileID, AvatarAlt: r.AvatarAlt, CardFileID: r.CardFileID, CardAlt: r.CardAlt}
				if err := s.decodeFaceAbout(h, selection, profile, nil, nil); err != nil {
					return nil, err
				}
			}
			setFaceRoom(h, r.RoomKind, r.RoomMessageCount, nil)
			listing.Headers.Place(h.ID, h)
		}
		return listing, nil
	})
}
