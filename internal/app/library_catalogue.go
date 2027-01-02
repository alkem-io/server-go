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
// platform admin list (013 F042), or an account's discovery-filtered packs; the terms and keyset after the cursor, and
// Total when the exact total is selected.
type LibraryCatalogueQuery struct {
	EntityType      string
	Admin           bool
	Account         *uuid.UUID
	Terms           []string
	Total           bool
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
	if _, err := clampPage(&first, libraryPageLimit); err != nil {
		return nil, err
	}
	query.Page = int32(first) // #nosec G115 -- first is at most libraryPageLimit after clampPage.
	if after != nil {
		cursor, err := decodeKeysetCursor(*after)
		if err != nil {
			return nil, err
		}
		query.AfterUnpromoted, query.AfterAt, query.AfterID = &cursor.Unpromoted, &cursor.At, &cursor.ID
	}
	return readDocument(ctx, s.Repository, func(ctx context.Context) (*LibraryItemPage, error) {
		total, items, hasNext, err := s.Repository.ReadLibraryCatalogue(ctx, query)
		result := &LibraryItemPage{Total: total, Items: items, HasNext: hasNext, HasPrevious: after != nil}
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

// catalogueTypes are the catalogue items: packs and hubs, each parented on its hosting account.
var catalogueTypes = []string{"innovation_pack", "innovation_hub"}

// catalogueHosts is the hosts the document's packs and hubs name, their catalogue fields read by the face read itself,
// whose actor faces are still to read.
func catalogueHosts(headers BootDocument, selection SpaceSelection) []uuid.UUID {
	var hosts []uuid.UUID // the shared read answers each actor once
	for _, header := range headers {
		if header != nil && slices.Contains(catalogueTypes, header.Type) && slices.Contains(selection.Fields, "host") && header.CanReadField("host") &&
			header.Details.HostID != nil && headers.Actor(*header.Details.HostID) == nil && !slices.Contains(hosts, *header.Details.HostID) {
			hosts = append(hosts, *header.Details.HostID)
		}
	}
	return hosts
}

// Apply gives a pack or hub header each catalogue field the request selects and its tier allows.
func (face CatalogueFace) Apply(header *NodeHeader, selected []string) {
	asked := func(header *NodeHeader, field string) bool {
		return slices.Contains(selected, field) && header.CanReadField(field)
	}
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
