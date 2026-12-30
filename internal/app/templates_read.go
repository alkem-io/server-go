package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type TemplateFace struct {
	Settings   json.RawMessage
	Ready      bool
	BodyID     *uuid.UUID
	Privileges []string
}

type TemplateFaceSelection struct {
	Ready, Body, Privileges bool
}

type TemplateDocument struct {
	Header  *NodeHeader
	Headers BootDocument
}

// One scoped template is admitted. The walk and its continuations reuse the
// caller's bound page read, without flattening document fields into that page.
func (s *SubtreeService) loadTemplateDocuments(ctx context.Context, headers BootDocument, selection *SpaceSelection) error {
	if selection == nil {
		return nil
	}
	var template *NodeHeader
	for _, header := range headers {
		if header == nil || header.Type != "template" || !header.CanReadField("documents") {
			continue
		}
		if template != nil {
			return &ValidationError{Message: "Template.documents requires a single template", Cause: domain.ErrInvalid}
		}
		template = header
	}
	if template == nil {
		return nil
	}
	// Documents are direct children or descend
	// through the body space and post containers.
	query := SubtreeQuery{
		Root: template.ID, RequireRoot: true, WelcomeOnly: true, MaxDepth: 1<<31 - 1,
		Types: []string{"space", "post", "document"}, Selection: *selection,
	}
	var documents []TemplateDocument
	var after *string
	for {
		page, err := s.Page(ctx, query, SubtreeListLimit, SubtreeListLimit, after)
		if err != nil || page == nil {
			return err
		}
		for _, row := range page.Rows {
			header := page.Headers[row.ID]
			if header.Type == "document" && header.Has("READ") {
				documents = append(documents, TemplateDocument{Header: header, Headers: page.Headers})
			}
		}
		if !page.HasNext {
			template.TemplateDocuments = documents
			return nil
		}
		after = &page.Rows[len(page.Rows)-1].Cursor
	}
}

type templateFaceRepository interface {
	ReadTemplateFaces(context.Context, []uuid.UUID, TemplateFaceSelection) (map[uuid.UUID]*TemplateFace, error)
	ReadStageDefaultTargets(context.Context, []uuid.UUID) (map[uuid.UUID]uuid.UUID, error)
}

func (s *SubtreeService) loadStageDefaults(ctx context.Context, headers BootDocument, selection SpaceSelection) ([]uuid.UUID, error) {
	if !slices.Contains(selection.Fields, "defaultTemplate") {
		return nil, nil
	}
	var stages []uuid.UUID
	for _, header := range headers {
		if !header.Has("READ") {
			continue
		}
		for _, stage := range header.Details.Stages {
			stages = append(stages, stage.ID)
		}
	}
	if len(stages) == 0 {
		return nil, nil
	}
	repo, ok := s.Repository.(templateFaceRepository)
	if !ok {
		return nil, fmt.Errorf("stage defaults: %w", domain.ErrUnavailable)
	}
	bindings, err := repo.ReadStageDefaultTargets(ctx, stages)
	if err != nil {
		return nil, err
	}
	var targets []uuid.UUID
	for _, header := range headers {
		if !header.Has("READ") || len(header.Details.Stages) == 0 {
			continue
		}
		header.StageDefaults = bindings
		for _, stage := range header.Details.Stages {
			if id, bound := bindings[stage.ID]; bound && headers[id] == nil {
				targets = append(targets, id)
			}
		}
	}
	slices.SortFunc(targets, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	return slices.Compact(targets), nil
}

func (s *SubtreeService) loadTemplateFaces(ctx context.Context, headers BootDocument, selection SpaceSelection) ([]uuid.UUID, error) {
	fields := selection.Fields
	settings := slices.Contains(fields, "settings")
	ready := slices.Contains(fields, "ready")
	body := slices.Contains(fields, "body")
	privileges := slices.Contains(selection.Can, "privileges")
	onlyBody := !settings && !ready && !privileges
	if onlyBody && !body {
		return nil, nil
	}
	var ids []uuid.UUID
	for id, header := range headers {
		if header != nil && header.Type == "template" && header.Has("READ") {
			// A rooted preview may already have the admitted body in its tree page.
			if onlyBody && header.Details.BodyID != nil && headers[*header.Details.BodyID] != nil {
				continue
			}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	repo, ok := s.Repository.(templateFaceRepository)
	if !ok {
		return nil, fmt.Errorf("template faces: %w", domain.ErrUnavailable)
	}
	faces, err := repo.ReadTemplateFaces(ctx, ids, TemplateFaceSelection{Ready: ready, Body: body, Privileges: privileges})
	if err != nil {
		return nil, err
	}
	return connectTemplateFaces(headers, ids, faces)
}

func connectTemplateFaces(headers BootDocument, ids []uuid.UUID, faces map[uuid.UUID]*TemplateFace) ([]uuid.UUID, error) {
	nodes := make(map[uuid.UUID]bool)
	for _, id := range ids {
		header, face := headers[id], faces[id]
		if face == nil {
			return nil, fmt.Errorf("template face: %w", domain.ErrNotFound)
		}
		header.Template = face
		if header.CanReadField("body") && face.BodyID != nil {
			header.Details.BodyID = face.BodyID
			if headers[*face.BodyID] == nil {
				nodes[*face.BodyID] = true
			}
		}
	}
	refs := make([]uuid.UUID, 0, len(nodes))
	for id := range nodes {
		refs = append(refs, id)
	}
	return refs, nil
}

// TemplateQuery selects the library's, a scope's or a scope's defaults' templates: no scope is the
// public library, an account scope its packs' templates, another scope its own; Defaults reads the scope's slots instead.
// Total counts a page's exact readable total when it is selected.
type TemplateQuery struct {
	Scope           *uuid.UUID
	Kinds, Terms    []string
	Defaults, Total bool
	AfterAt         *time.Time
	AfterID         *uuid.UUID
	Page            *int32
}

// TemplateSet is one statement's verdicts: the scope's own READ and face, the exact readable total when asked, the readable
// page after the cursor, newest first, whether a readable template follows it and, for defaults, each slot with its readable
// template.
type TemplateSet struct {
	ScopeRead, ScopeFace bool
	HasNext              bool
	Total                int
	IDs                  []uuid.UUID
	Created              []time.Time
	Slots                []TemplateDefault
}

type TemplateDefault struct {
	Slot       string     `json:"slot"`
	StageID    *uuid.UUID `json:"stage_id"`
	StageName  *string    `json:"stage_name"`
	TemplateID *uuid.UUID `json:"template_id"` // nil: none declared, or a template the caller may not read
}

// TemplatePage is a template list: its ids in order with their headers from the shared reader by id.
type TemplatePage struct {
	Total                *int
	IDs                  []uuid.UUID
	Created              []time.Time
	Headers              BootDocument
	HasNext, HasPrevious bool
}

func (p *TemplatePage) Cursor(i int) string {
	return encodeJSONCursor(membershipCursor{At: p.Created[i], ID: p.IDs[i]})
}

// Templates reads a template list: a library page (first set) or a scope's complete list.
func (s *BootService) Templates(ctx context.Context, query TemplateQuery, first *int, after *string, selection SpaceSelection) (*TemplatePage, error) {
	if after != nil {
		cursor, err := decodeKeysetCursor(*after)
		if err != nil {
			return nil, err
		}
		query.AfterAt, query.AfterID = &cursor.At, &cursor.ID
	}
	if first != nil {
		if *first < 1 {
			return nil, domain.ErrInvalid
		}
		size := min(*first, templatesPageLimit)
		first = &size
		n := int32(size) // #nosec G115 -- size is at most templatesPageLimit.
		query.Page = &n
	}
	return readDocument(ctx, s.Repository, func(ctx context.Context) (*TemplatePage, error) {
		set, err := s.templateSet(ctx, query)
		if err != nil {
			return nil, err
		}
		page := &TemplatePage{IDs: set.IDs, Created: set.Created, HasNext: set.HasNext, HasPrevious: after != nil}
		if first != nil {
			page.Total = &set.Total
		}
		page.Headers, err = s.listHeaders(ctx, page.IDs, selection, true)
		return page, err
	})
}

// TemplateDefaults reads a scope's slot and stage defaults; a template the caller may not read is no template.
func (s *BootService) TemplateDefaults(ctx context.Context, scope uuid.UUID, selection SpaceSelection) ([]TemplateDefault, BootDocument, error) {
	var defaults []TemplateDefault
	headers, err := readDocument(ctx, s.Repository, func(ctx context.Context) (BootDocument, error) {
		set, err := s.templateSet(ctx, TemplateQuery{Scope: &scope, Defaults: true})
		if err != nil {
			return nil, err
		}
		defaults = set.Slots
		return s.listHeaders(ctx, set.IDs, selection, true)
	})
	return defaults, headers, err
}

// templateSet gives a scoped read the existence disclosure node gives: neither READ nor READ_META on the scope is an
// unknown scope, its face alone a forbidden one.
func (s *BootService) templateSet(ctx context.Context, query TemplateQuery) (*TemplateSet, error) {
	set, err := s.Repository.ReadTemplates(ctx, query)
	switch {
	case err != nil:
		return nil, err
	case query.Scope != nil && !set.ScopeFace:
		return nil, domain.ErrNotFound
	case query.Scope != nil && !set.ScopeRead:
		return nil, domain.ErrForbidden
	}
	return set, nil
}

// listHeaders reads a list's values through the shared reader by id, in the same read scope; in a list made at READ, a row
// the reader no longer answers at READ refuses the list rather than dropping a row.
func (s *BootService) listHeaders(ctx context.Context, ids []uuid.UUID, selection SpaceSelection, read bool) (BootDocument, error) {
	if len(ids) == 0 {
		return BootDocument{}, nil
	}
	if s.Reader == nil {
		return nil, domain.ErrUnavailable
	}
	listing, err := s.Reader.Repository.ReadSubtreePage(ctx, SubtreeQuery{IDs: ids, Keyed: true, Selection: selection}, nil, nil, len(ids))
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if read && !listing.Headers[id].Has("READ") {
			return nil, domain.ErrNotFound
		}
	}
	return listing.Headers, s.Reader.loadPageFaces(ctx, listing, selection, nil)
}
