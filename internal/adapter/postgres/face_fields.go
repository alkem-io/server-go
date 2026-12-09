package postgres

import (
	"errors"
	"slices"
	"time"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func faceFieldsFor(actor bool, fields, actorFields []string) []string {
	if actor {
		return actorFields
	}
	return fields
}

func setFaceFields(h *app.NodeHeader, requested, allowed []string, actor bool) {
	h.Details.ReadFieldVerdicts = make(map[string]bool, len(requested))
	for _, field := range requested {
		h.Details.ReadFieldVerdicts[field] = slices.Contains(allowed, field)
	}
	h.Details.IsActor, h.Details.BootSupported = actor, !actor
}

func setFaceCan(h *app.NodeHeader, known, granted []string) {
	for _, name := range known {
		h.Details.ReadFieldVerdicts["can."+name] = slices.Contains(granted, name)
	}
}

func setFaceLabels(h *app.NodeHeader, allowed []string, handle, displayName, tagline *string, parts []string, root bool) {
	// Actor mappers need the handle even when it is absent from the exposed actor fields.
	h.Handle = shown(slices.Contains(allowed, "handle") || h.Details.IsActor, handle)
	h.DisplayName = shown(slices.Contains(allowed, "displayName"), displayName)
	h.Tagline = shown(slices.Contains(allowed, "tagline"), tagline)
	if slices.Contains(allowed, "url") {
		h.URLParts, h.URLRoot = parts, root
	}
}

func setSpaceFaceFields(h *app.NodeHeader, status *string, pinned *bool, order, depth *int32, open bool) {
	h.SortOrder = order
	if depth != nil {
		kind, n := h.Type, int(*depth)
		h.Kind, h.Details.Depth, h.Status, h.Pinned = &kind, &n, status, pinned
		h.Details.IsContentPublic = open
	}
}

func setFaceTags(h *app.NodeHeader, allowed, tags []string) {
	if slices.Contains(allowed, "tags") {
		h.Tags = tags
		if h.Tags == nil {
			h.Tags = []string{}
		}
	}
}

func setFaceRoom(h *app.NodeHeader, kind string, count int32, last *time.Time) {
	if kind != "" {
		h.Details.Room = &app.NativeRoom{ID: h.ID, Kind: kind, MessageCount: int(count), LastMessageAt: last}
	}
}

func (s *Store) decodeFaceAbout(h *app.NodeHeader, selection app.SpaceSelection, profile sqlc.Profile, banner []byte, values []metaValue) error {
	fields, filters := selection.MetaSelection()
	if h.Details.IsActor {
		fields, filters = selection.ActorFields, selection.ActorFacets
	}
	if !slices.Contains(fields, "about") {
		return nil
	}
	if s.meta == nil {
		return errors.New("meta definitions not loaded")
	}
	meta, err := s.meta.scan(h, profile, banner, values, fields, filters, false)
	if err != nil {
		return err
	}
	h.Details.Meta, h.Details.Links = meta, meta.Links
	if h.Details.Actor != nil {
		h.Details.Actor.Links = meta.Links
	}
	return nil
}
