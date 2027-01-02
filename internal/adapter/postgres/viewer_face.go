package postgres

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func viewerFieldsOnly(selection app.SpaceSelection) bool {
	if selection.ActorFields == nil || selection.Parents || len(selection.Can) != 0 || len(selection.Facets) != 0 {
		return false
	}
	for _, field := range selection.Fields {
		switch field {
		case "id", "__typename", "entityType", "url", "handle", "kind", "status", "depth", "createdAt":
		default:
			return false
		}
	}
	for _, field := range selection.ActorFields {
		switch field {
		case "id", "__typename", "actorType", "entityType", "url", "about", "displayName", "tagline", "facets",
			"settings", "settings.home_space.id", "notificationPrefs", "firstName", "lastName":
		default:
			return false
		}
	}
	if len(selection.ActorFacets) == 0 {
		return !slices.Contains(selection.ActorFields, "facets")
	}
	return !slices.ContainsFunc(selection.ActorFacets, func(f app.FacetFilter) bool {
		return f.Namespace == nil || *f.Namespace != "profile" || len(f.Names) != 1 || f.Names[0] != "avatar"
	})
}

func (s *Store) readViewerFace(ctx context.Context, selection app.SpaceSelection) (*app.SubtreeListing, error) {
	fields := append(slices.Clone(selection.Fields), spaceMapperFields...)
	params := sqlc.ReadViewerFaceParams{Fields: fields, ActorFields: selection.ActorFields}
	if s.meta != nil {
		params.MetaTiers, params.MetaLinkTiers = s.meta.demand, s.meta.linkPolicy
	}
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (*app.SubtreeListing, error) {
		rows, err := bound.q.ReadViewerFace(ctx, params)
		if err != nil {
			return nil, fmt.Errorf("viewer face: %w", mapErr(err))
		}
		listing := &app.SubtreeListing{Headers: make(app.BootDocument, len(rows))}
		values := map[uuid.UUID][]metaValue{}
		for i := range rows {
			r := &rows[i]
			if r.MetaCarrier != "" {
				owner := uuid.UUID(r.MetaOwner.Bytes)
				value := metaValue{carrier: r.MetaCarrier, key: *r.MetaKey, raw: r.MetaValue, flags: r.MetaFlags}
				if r.MetaItem.Valid {
					value.item = (*uuid.UUID)(&r.MetaItem.Bytes)
				}
				values[owner] = append(values[owner], value)
			}
		}
		for i := range rows {
			r := &rows[i]
			if r.ID == nil && r.MetaCarrier != "" {
				continue
			}
			listing.FiltersValid, listing.CursorValid, listing.Ended, listing.Order = true, true, true, "preorder"
			if r.ID == nil {
				continue
			}
			h, err := s.viewerFaceHeader(r, fields, selection, values[*r.ID])
			if err != nil {
				return nil, err
			}
			listing.Headers.Place(h.ID, h)
		}
		for _, header := range listing.Headers {
			s.foldPageFields(header, values[header.ID], listing.Headers)
		}
		return listing, readPageExtras(ctx, bound, listing.Headers, fields, selection)
	})
}

func (s *Store) viewerFaceHeader(r *sqlc.ReadViewerFaceRow, fields []string, selection app.SpaceSelection, values []metaValue) (*app.NodeHeader, error) {
	h := &app.NodeHeader{ID: *r.ID, ParentID: r.Link, Type: string(r.EntityType.AuthzEntityType)}
	if r.Ref != nil {
		h.CreatedAt, h.Privileges = *r.CreatedAt, r.Privileges
		actor := *r.Ref == "actor"
		setFaceFields(h, faceFieldsFor(actor, fields, selection.ActorFields), r.AllowedFields, actor)
		setFaceLabels(h, r.AllowedFields, r.Handle, r.DisplayName, r.Tagline, r.UrlParts, r.UrlRoot != nil && *r.UrlRoot)
		setSpaceFaceFields(h, r.Status, nil, nil, r.Depth, false)
		if actor {
			h.Details.Actor = &app.ActorDetails{Identity: &app.ActorIdentity{FirstName: r.FirstName, LastName: r.LastName}}
			h.Details.UndeclaredFields = r.UndeclaredFields
			if r.HandlePolicy != nil {
				h.Details.HandlePolicy = *r.HandlePolicy
			}
			if slices.Contains(r.AllowedFields, "settings.home_space.id") {
				h.Details.HomeSpaceID = r.HomeID
			}
			if err := decodeActorSettings(h, r.Settings, subspaceSidebar{r.SubspaceSidebarPhase != nil && *r.SubspaceSidebarPhase, r.SubspaceSidebar},
				r.MaskedLeaves, r.AllowedFields, s.schemas); err != nil {
				return nil, err
			}
		}
		if err := s.decodeFaceAbout(h, selection, sqlc.Profile{AvatarFileID: r.AvatarFileID, AvatarAlt: r.AvatarAlt}, nil, values); err != nil {
			return nil, err
		}
	}
	return h, nil
}
