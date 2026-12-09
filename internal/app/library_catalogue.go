package app

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// LibraryCatalogueQuery is one innovation library page of packs or hubs: the public library, or with Admin the
// platform admin list (013 F042), or an account's discovery-filtered packs; the terms and keyset after the cursor.
type LibraryCatalogueQuery struct {
	EntityType      string
	Admin           bool
	Account         *uuid.UUID
	Terms           []string
	AfterUnpromoted *bool
	AfterAt         *time.Time
	AfterID         *uuid.UUID
	Page            int32
}

// LibraryItem is a pack's or hub's place in the promoted-first, newest-first order.
type LibraryItem struct {
	ID         uuid.UUID
	CreatedAt  time.Time
	Unpromoted bool
}

func (p LibraryItem) Cursor() string {
	return encodeJSONCursor(membershipCursor{Unpromoted: p.Unpromoted, At: p.CreatedAt, ID: p.ID})
}

// LibraryItemPage is a catalogue page, the exact total and the items' headers from the shared reader by id.
type LibraryItemPage struct {
	Total                int
	Items                []LibraryItem
	Headers              BootDocument
	HasNext, HasPrevious bool
}

// LibraryCatalogue reads an innovation library page of packs or hubs (legacy library.service.ts:73-80,202-223 at 77fb57b60)
// or a platform admin list of them (legacy platform.admin.resolver.fields.ts:105-150); an admin list row is served at its
// own tiers, as the list privilege does not READ it.
func (s *BootService) LibraryCatalogue(ctx context.Context, query LibraryCatalogueQuery, first int, after *string, selection SpaceSelection) (*LibraryItemPage, error) {
	page, err := clampPage(first, 500) // the list's own limit until release
	if err != nil {
		return nil, err
	}
	query.Page = page
	if after != nil {
		cursor, err := decodeKeysetCursor(*after)
		if err != nil {
			return nil, err
		}
		query.AfterUnpromoted, query.AfterAt, query.AfterID = &cursor.Unpromoted, &cursor.At, &cursor.ID
	}
	return readDocument(ctx, s.Repository, func(ctx context.Context) (*LibraryItemPage, error) {
		total, items, err := s.Repository.ReadLibraryCatalogue(ctx, query)
		result := &LibraryItemPage{Total: total, Items: items, HasNext: len(items) > first, HasPrevious: after != nil}
		if result.HasNext {
			result.Items = items[:first]
		}
		ids := make([]uuid.UUID, len(result.Items))
		for i, item := range result.Items {
			ids[i] = item.ID
		}
		if err == nil {
			result.Headers, err = s.listHeaders(ctx, ids, selection, !query.Admin && query.Account == nil)
		}
		return result, err
	})
}

// CatalogueFace is a pack's or hub's host, the owner of its hosting account, its discovery pair and subdomain when read,
// and the count of a pack's templates the caller may READ.
type CatalogueFace struct {
	Host           uuid.UUID
	Templates      int
	Listed         *bool
	DiscoveryScope *string
	Subdomain      *string
}

type catalogueFaceRepository interface {
	// ReadCatalogueFaces reads the hosts, the template counts when count, and the discovery pairs and subdomains when pair.
	ReadCatalogueFaces(ctx context.Context, ids []uuid.UUID, count, pair bool) (map[uuid.UUID]CatalogueFace, error)
}

// catalogueTypes are the catalogue items: packs and hubs, each parented on its hosting account.
var catalogueTypes = []string{"innovation_pack", "innovation_hub"}

// loadCatalogueFaces gives every pack and hub the document holds its selected host, discovery pair, subdomain and template
// count where its tier allows them, in one statement for all of them; it returns the
// hosts whose actor faces are still to read.
func (s *SubtreeService) loadCatalogueFaces(ctx context.Context, headers BootDocument, selection SpaceSelection) ([]uuid.UUID, error) {
	asked := func(header *NodeHeader, field string) bool {
		return slices.Contains(catalogueTypes, header.Type) && slices.Contains(selection.Fields, field) && header.CanReadField(field)
	}
	pairFields := []string{"listed", "searchVisibility", "subdomain"} // read from the item's own table
	fields := append([]string{"host", "templateCount"}, pairFields...)
	var ids []uuid.UUID
	for id, header := range headers {
		if header != nil && slices.ContainsFunc(fields, func(field string) bool { return asked(header, field) }) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	repo, ok := s.Repository.(catalogueFaceRepository)
	if !ok {
		return nil, fmt.Errorf("catalogue faces: %w", domain.ErrUnavailable)
	}
	pair := slices.ContainsFunc(pairFields, func(field string) bool { return slices.Contains(selection.Fields, field) })
	faces, err := repo.ReadCatalogueFaces(ctx, ids, slices.Contains(selection.Fields, "templateCount"), pair)
	if err != nil {
		return nil, err
	}
	var hosts []uuid.UUID // the shared read answers each actor once
	for _, id := range ids {
		header, face := headers[id], faces[id]
		face.apply(header, asked)
		if asked(header, "host") && headers.Actor(face.Host) == nil {
			hosts = append(hosts, face.Host)
		}
	}
	return hosts, nil
}

// apply gives a header each face field its selection asks and its tier allows.
func (face CatalogueFace) apply(header *NodeHeader, asked func(*NodeHeader, string) bool) {
	if asked(header, "templateCount") {
		header.Details.TemplateCount = &face.Templates
	}
	if asked(header, "listed") {
		header.Listed = face.Listed
	}
	if asked(header, "searchVisibility") {
		header.Discovery = face.DiscoveryScope
	}
	if asked(header, "subdomain") {
		header.Details.Subdomain = face.Subdomain
	}
	if asked(header, "host") {
		header.Details.HostID = &face.Host
	}
}

type HubDetail struct {
	Owner     uuid.UUID
	Selection *CatalogueSelection
	Target    *uuid.UUID
	SortOrder int
	Role      string
	Actor     bool
}

type hubDetailRepository interface {
	ReadHubDetails(ctx context.Context, selected, curated []uuid.UUID, verifyRead bool) ([]HubDetail, error)
}

type hubPageDetails struct {
	id   uuid.UUID
	rows []HubDetail
}

func (s *SubtreeService) prepareHubPage(ctx context.Context, id uuid.UUID, selection SpaceSelection) (*hubPageDetails, error) {
	var selected, curated []uuid.UUID
	if slices.Contains(selection.Fields, "selection") {
		selected = []uuid.UUID{id}
	}
	if selection.HubCurated {
		curated = []uuid.UUID{id}
	}
	if len(selected)+len(curated) == 0 {
		return nil, nil
	}
	repo, ok := s.Repository.(hubDetailRepository)
	if !ok {
		return nil, fmt.Errorf("hub details: %w", domain.ErrUnavailable)
	}
	rows, err := repo.ReadHubDetails(ctx, selected, curated, true)
	if err != nil {
		return nil, err
	}
	return &hubPageDetails{id: id, rows: rows}, nil
}

func hubTargets(details []HubDetail) (nodes, actors []uuid.UUID) {
	for _, detail := range details {
		switch {
		case detail.Target == nil:
		case detail.Actor:
			actors = append(actors, *detail.Target)
		default:
			nodes = append(nodes, *detail.Target)
		}
	}
	return nodes, actors
}

func applyHubDetails(headers BootDocument, details []HubDetail) {
	for _, detail := range details {
		header := headers[detail.Owner]
		if !header.Has("READ") {
			continue
		}
		if detail.Target == nil {
			if header.CanReadField("selection") {
				header.Details.HubSelection = detail.Selection
			}
		} else if header.Details.CuratedConfigured && headers[*detail.Target].FaceVisible() {
			header.Details.Curated = append(header.Details.Curated, BootReference{TargetID: *detail.Target, Role: detail.Role, SortOrder: detail.SortOrder})
		}
	}
}

func (h *hubPageDetails) apply(headers BootDocument, selection SpaceSelection) {
	if header := headers[h.id]; header.Has("READ") && selection.HubCurated {
		header.Details.CuratedConfigured = true
	}
	applyHubDetails(headers, h.rows)
}

// Hub fields are read only for admitted hubs. Their references use the ordinary node and actor face batches.
func (s *SubtreeService) loadHubDetails(ctx context.Context, headers BootDocument, selection SpaceSelection, prepared *hubPageDetails) error {
	if prepared != nil {
		prepared.apply(headers, selection)
		return nil
	}
	if !slices.Contains(selection.Fields, "selection") && !selection.HubCurated {
		return nil
	}
	var selected, curated []uuid.UUID
	for id, header := range headers {
		if !header.Has("READ") || header.Type != "innovation_hub" {
			continue
		}
		if slices.Contains(selection.Fields, "selection") && header.CanReadField("selection") {
			selected = append(selected, id)
		}
		if selection.HubCurated {
			curated = append(curated, id)
			header.Details.CuratedConfigured = true
		}
	}
	if len(selected)+len(curated) == 0 {
		return nil
	}
	repo, ok := s.Repository.(hubDetailRepository)
	if !ok {
		return fmt.Errorf("hub details: %w", domain.ErrUnavailable)
	}
	details, err := repo.ReadHubDetails(ctx, selected, curated, false)
	if err != nil {
		return err
	}
	nodes, actors := hubTargets(details)
	if err := s.readFaceNodes(ctx, headers, selection, nodes, actors); err != nil {
		return err
	}
	applyHubDetails(headers, details)
	return nil
}
