package app

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type SubtreeRow struct {
	ID     uuid.UUID
	Cursor string
}
type SubtreePage struct {
	Rows                 []SubtreeRow
	Headers              BootDocument
	HasNext, HasPrevious bool
	Scope                string
	Total                *int // the exact filtered total of a PLATFORM_LIST_SPACES holder's top-level list
}
type SubtreeRepository interface {
	ReadScope
	ReadSubtreePage(ctx context.Context, query SubtreeQuery, after *uuid.UUID, order *string, first int) (*SubtreeListing, error)
	// ResolveStanding reads the viewer's standing once for the faces of a loaded page whose selection asks for it: the page
	// whose faces are still loading when its own read ends (ContentStanding) resolves it here, after they are loaded.
	ResolveStanding(ctx context.Context, headers BootDocument, selection SpaceSelection) error
	HubHostID(ctx context.Context, host string) (*uuid.UUID, error)
}
type SubtreeService struct {
	Repository SubtreeRepository
	Faces      PostFaceRepository // the Post statement, for a selection that names post or document face fields
	Posts      *PostService
	Accounts   PlatformFieldReader // the accounts the page's actor fields select
}

// SpaceSelection is what a read selects: each listed space's Space and About field names and SpaceCan flags, whether its leads
// and parents are read, and the Actor fields of every actor face. The two facet sets follow their respective field sets.
type SpaceSelection struct {
	CommentRoom              *SpaceSelection `json:"-"` // nested face only; never controls the ranked page
	Fields, Can, ActorFields []string
	UserCredentialFields     []string            `json:"-"` // The direct User selection on Query.node, never a list demand.
	ActorSettingsInternal    bool                `json:"-"` // viewer helpers need base settings without the Actor.settings view
	SummaryFields            map[string][]string `json:"-"` // typed selections already represented in Fields for cursor binding
	Facets, ActorFacets      FacetFilters        `json:",omitempty"`
	ProjectedFacets          FacetFilters        `json:",omitempty"`
	ReferencePaths           []string            `json:"-"` // nested face selection only; list order and visibility do not use it
	Leads, Parents           bool
	Issuers, Payloads        bool                       `json:"-"` // Document.attestations selects issuer (one read of their faces once the batch names them) or payloadFile
	Account                  bool                       // the viewer's account summary (Viewer.account)
	Platform                 bool                       // the viewer's platform roles and privileges (Viewer.platformRoles, platformPrivileges)
	Hosted                   *SpaceSelection            // Viewer.account.hosted's rows, when selected
	AccountPlans             bool                       // AccountSummary.planAssignments is selected
	AccountHost              bool                       `json:",omitempty"` // AccountSummary.host is selected
	AccountDetails           bool                       `json:",omitempty"` // AccountSummary selects plans, creation or transfer details.
	AccountID                bool                       `json:",omitempty"` // Actor.account{id} alone: read where no declared reference answers it
	PlatformFields           *PlatformSelection         // the actor fields declared at the platform, when selected
	Host                     bool                       // Space.host: the hosting account's owner, an actor face like a lead
	HubCurated               bool                       `json:",omitempty"` // InnovationHub.curated is separate from Space.curated.
	ChildDepths              map[string]int32           `json:",omitempty"` // the walk below a root of each type a node document's lists declare: a forum's categories 1 (their posts 2), a category's posts 1
	OwnerAccounts            map[string]*SpaceSelection // each actor field's Actor.account of the faces only the page names
	HostedDepth              int                        `json:",omitempty"` // how deep Account.hosted and AccountSummary.host nest under the accounts selected here: the rounds of late rows their placement reads
	SubspaceDepth            int                        `json:",omitempty"` // how deep Space.subspaces nests: the rounds of child faces completeFaces reads
	Total                    bool                       // SpaceConnection.totalCount: exact for a PLATFORM_LIST_SPACES holder, else null
	PostFields               PostReadFields             `json:",omitzero"` // keyed post extras prepared from the request's selection
	PostResponses            []PostSelection            `json:"-"`
	ResponseFields           PostReadFields             `json:"-"`
	TemplateDocuments        *SpaceSelection            `json:",omitempty"` // the separate document projection of one template
	MembershipStatus         bool                       `json:",omitempty"` // the page's own faces select the viewer's standing: a flag, status, request or joining preview
	AncestorStanding         uint64                     `json:",omitempty"` // bit d is set when the selection asks the viewer's standing of the ancestor d levels above a page face (1 is the parent)
	ClosestStanding          uint64                     `json:",omitempty"` // as AncestorStanding, for the closest readable face of a resolved path: bit 0 that face, bit d its d-th ancestor
	SpaceStanding            uint64                     `json:",omitempty"` // the same for the space containing a node (a post's space)
	ContentStanding          uint64                     `json:",omitempty"` // the same for each space a post's content lists, whose faces are loaded after the page: the page resolves their standing late
	RefStanding              uint64                     `json:",omitempty"` // the same for the structural faces (template children, curated items) a nested selection reaches
	SubspaceStanding         uint64                     `json:",omitempty"` // the same for Space.subspaces: bit n-1 the children n nestings below the page, whose faces each round loads after the page
	Requested                StandingRequests           `json:",omitzero"`  // among the faces the masks above ask about, those whose selection also asks the request or the joining preview
	MembershipRequestFields  []string                   `json:",omitempty"` // nil when the request summary is not selected
}

// MetaSelection includes facets used by typed fields while preserving the
// caller's ordinary field selection and an unrestricted About.facets request.
func (s SpaceSelection) MetaSelection() ([]string, FacetFilters) {
	if len(s.ProjectedFacets) == 0 || (slices.Contains(s.Fields, "facets") && len(s.Facets) == 0) {
		return s.Fields, s.Facets
	}
	fields := slices.Clone(s.Fields)
	for _, required := range []string{"about", "facets"} {
		if !slices.Contains(fields, required) {
			fields = append(fields, required)
		}
	}
	return fields, append(slices.Clone(s.Facets), s.ProjectedFacets...)
}

// SubtreeQuery is one subtree, node, resolve or subspace read; a hidden or unknown required root is null.
type SubtreeQuery struct {
	hub                      *hubPageDetails
	MetaOnly                 bool
	Root                     uuid.UUID
	Handles                  []string    // resolve(url): the route lookup's deepest match is the root
	Actors                   []uuid.UUID // actor faces read without a root (the viewer, the Matrix sync profiles)
	IDs                      []uuid.UUID // page rows read by id without a root (the template reads' page)
	Keyed                    bool        // route and explicit keys only, with no subtree or list to page
	Viewer                   bool        // the bound viewer's actor face
	List                     *SpaceList  // a spaces root list instead of the walk: Root's children, or the top level when Root is nil
	MaxDepth                 int32
	ListFirst                int // the bound of the lists Selection.ChildDepths walks, when the root is of their declaring type
	IncludeRoot, RequireRoot bool
	Types, Kinds             []string
	KindTypes                *[]string `json:",omitempty"` // when supplied, kinds limits only these types
	WelcomeOnly              bool      `json:",omitempty"` // descend only through children of the requested types
	StopAt                   []string  // Stop descent below the root at these types. Types selects which faces are returned.
	Selection                SpaceSelection
}

// SpaceList is a spaces root list: ordered candidates decided by F1 in bounded chunks (top level by creation,
// a space's children in its sort_mode); a face-only row is listed only when every FilterKeys entry is a declared
// read_meta_filter.
type SpaceList struct {
	Statuses, FilterKeys []string
	Account              *uuid.UUID `json:",omitempty"` // include the account’s roots and descendants (H-space-d1)
	AccountOf            *uuid.UUID `json:",omitempty"` // resolve the account of an UPDATE-authorized host space
	Public               *bool      `json:",omitempty"` // select by the stored content privacy, before the page and total
	Membership           bool       // the spaces the actor holds the space type's declared entry role on, at any depth
	IncludeChildren      bool       `json:",omitempty"` // expand readable anchors by one level in the same membership list
	MostActiveDays       *int       // levels 0 and 1 ranked by their own visible activity over these days
	Recent               bool       // the directly joined spaces by the actor's own latest activity, latest first
	Newest               bool       `json:",omitempty"` // the top level newest first, no promoted group (legacy getAllSpaces)
}

// SubtreeListing is a page statement's rows (first+1 at most, pre-order), headers, filter, root, cursor, walk state.
type SubtreeListing struct {
	hub                                           *hubPageDetails
	Rows                                          []uuid.UUID
	Headers                                       BootDocument
	FiltersValid, RootVisible, CursorValid, Ended bool
	LocatorDepth                                  int
	Order                                         string // a list's current order name, encoded into its cursors
	Total                                         *int   // the exact filtered total of a PLATFORM_LIST_SPACES holder's list
}

// bound is a read's row bound: first, or ListFirst once the statement walked a node read's lists below a root of their
// declaring type (subtree.sql list_depth), complete to it and unpaginated (010 R45).
func (q SubtreeQuery) bound(headers BootDocument, first int) int {
	if root := headers[q.Root]; q.ListFirst > 0 && root != nil && q.Selection.ChildDepths[root.Type] > 0 {
		return q.ListFirst
	}
	return first
}

// ErrVisitBudget refuses a walk ended before first+1 rows: no short page.
var ErrVisitBudget = fmt.Errorf("subtree visit budget exhausted: %w", domain.ErrUnavailable)

// pageCursor is the opaque continuation of a read root: the last listed row, the request scope and the order.
type pageCursor struct {
	Version int       `json:"version"`
	ID      uuid.UUID `json:"id"`
	Scope   string    `json:"scope"`
	Order   string    `json:"order"`
}

func (c pageCursor) encode() string {
	raw, _ := json.Marshal(c) // a version, a UUID and two strings always marshal
	return base64.RawURLEncoding.EncodeToString(raw)
}

// CheckPage runs the page checks that read no data, so a preflight refuses the whole operation before any root runs.
func CheckPage(ctx context.Context, query SubtreeQuery, first int, after *string) error {
	_, _, err := pageStart(ctx, query, first, after)
	return err
}

// pageStart checks the page size and depth, binds the cursor to the request scope and, for a walk, to pre-order; a list
// checks its order in the statement, against the parent's current one.
func pageStart(ctx context.Context, query SubtreeQuery, first int, after *string) (string, *pageCursor, error) {
	if query.MaxDepth < 0 || first < 1 || first > SpacesPageSize {
		return "", nil, domain.ErrInvalid
	}
	scope := subtreeScope(ctx, query)
	position, err := pagePosition(after, scope)
	if err == nil && position != nil && query.List == nil && position.Order != "preorder" {
		err = domain.ErrInvalid
	}
	return scope, position, err
}

// pagePosition decodes a client cursor issued for this scope; nil without one. A list checks the order in its statement.
func pagePosition(token *string, scope string) (*pageCursor, error) {
	if token == nil {
		return nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(*token)
	if err != nil {
		return nil, domain.ErrInvalid
	}
	decoder, cursor := json.NewDecoder(bytes.NewReader(raw)), pageCursor{}
	decoder.DisallowUnknownFields()
	if decoder.Decode(&cursor) != nil || decoder.InputOffset() != int64(len(raw)) || cursor.Version != 1 || // one envelope only
		cursor.ID == uuid.Nil || cursor.Scope != scope {
		return nil, domain.ErrInvalid
	}
	return &cursor, nil
}

// subtreeScope binds a cursor to the whole request and the bound actor.
func subtreeScope(ctx context.Context, query SubtreeQuery) string {
	actor := ActorFrom(ctx)
	raw, _ := json.Marshal(struct { // strings, booleans, numbers and UUIDs always marshal
		Query                SubtreeQuery
		Requester, Effective uuid.UUID
	}{query, actor.Requester, actor.Effective})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// Page validates the cursor before entering the actor read scope. The shared
// tree statement and selected supplemental reads use that same scope.
func (s *SubtreeService) Page(ctx context.Context, query SubtreeQuery, first int, after *string) (*SubtreePage, error) {
	if query.Root == entity.PlatformID {
		query.RequireRoot = false // the platform node needs no visibility of its own: its readable spaces answer, anonymous too
	}
	cursorScope, position, err := pageStart(ctx, query, first, after)
	if err != nil {
		return nil, err
	}
	var scope ReadScope = s.Repository
	if s.Faces != nil {
		scope = s.Faces
	}
	return readDocument(ctx, scope, func(ctx context.Context) (*SubtreePage, error) {
		return s.page(ctx, query, first, cursorScope, position, nil)
	})
}

// loadPageFaces is LoadFaces, then D0 step 2 with what the root read before its page (reads, nil for none).
func (s *SubtreeService) loadPageFaces(ctx context.Context, listing *SubtreeListing, selection SpaceSelection, reads *accountReads) error {
	if err := s.completeFaces(ctx, listing.Headers, selection, listing.hub); err != nil {
		return err
	}
	if len(selection.PostResponses) > 0 {
		if s.Posts == nil {
			return domain.ErrUnavailable
		}
		if err := s.Posts.loadCardResponses(ctx, listing, selection.PostResponses, selection.ResponseFields); err != nil {
			return err
		}
	}
	if selection.ContentStanding != 0 {
		if err := s.Repository.ResolveStanding(ctx, listing.Headers, selection); err != nil {
			return err
		}
	}
	return s.ownerAccounts(ctx, listing.Headers, listing.Rows, selection, reads)
}

// ownerAccounts is D0 step 2 after a page, its faces loaded, in its read scope: what the root read before it (reads, nil
// for none), the accounts its rows' own actor faces select and those its actor fields select of the faces only the page
// names.
func (s *SubtreeService) ownerAccounts(ctx context.Context, headers BootDocument, rows []uuid.UUID, selection SpaceSelection, reads *accountReads) error {
	reads = cmp.Or(reads, new(accountReads))
	reads.demand(slices.DeleteFunc(slices.Clone(rows), func(id uuid.UUID) bool { return !headers.face(id).CanReadField("account") }), selection)
	if len(reads.requested)+len(reads.idOnly) == 0 && len(selection.OwnerAccounts) == 0 || s.Accounts == nil {
		return nil // without an accounts reader a selected account answers the subtree-owners marker
	}
	return reads.place(ctx, s.Accounts, headers, selection, s.lateFaces)
}

// lateFaces reads a page's late rows by id into their own document and loads them with the page's face loader.
func (s *SubtreeService) lateFaces(ctx context.Context, query SubtreeQuery) (BootDocument, error) {
	late := BootDocument{}
	if err := s.readFaceQuery(ctx, late, query); err != nil {
		return nil, err
	}
	return late, s.completeFaces(ctx, late, query.Selection, nil)
}

func (s *SubtreeService) page(ctx context.Context, query SubtreeQuery, first int, scope string, position *pageCursor, reads *accountReads) (*SubtreePage, error) {
	var at *uuid.UUID
	var order *string
	if position != nil {
		at, order = &position.ID, &position.Order
	}
	listing, err := s.Repository.ReadSubtreePage(ctx, query, at, order, first)
	if err != nil {
		return nil, err
	}
	first = query.bound(listing.Headers, first)
	switch {
	case !listing.FiltersValid:
		return nil, domain.ErrInvalid
	case query.List != nil && query.List.AccountOf != nil && !listing.RootVisible:
		return nil, domain.ErrForbidden
	case query.RequireRoot && !listing.RootVisible:
		return nil, nil // hidden and unknown roots are the same null
	case !listing.CursorValid:
		return nil, domain.ErrInvalid
	case len(listing.Rows) <= first && !listing.Ended:
		return nil, ErrVisitBudget
	}
	returned := *listing // the rows the page answers, never the first+1 lookahead
	returned.hub = query.hub
	returned.Rows = listing.Rows[:min(first, len(listing.Rows))]
	if err := s.loadPageFaces(ctx, &returned, query.Selection, reads); err != nil {
		return nil, err
	}
	if err := s.loadTemplateDocuments(ctx, listing.Headers, query.Selection.TemplateDocuments); err != nil {
		return nil, err
	}
	page := &SubtreePage{Headers: listing.Headers, HasPrevious: position != nil, HasNext: len(listing.Rows) > first, Scope: scope, Total: listing.Total}
	orderName := cmp.Or(listing.Order, "preorder")
	for _, id := range listing.Rows[:min(first, len(listing.Rows))] {
		page.Rows = append(page.Rows, SubtreeRow{ID: id, Cursor: pageCursor{Version: 1, ID: id, Scope: scope, Order: orderName}.encode()})
	}
	return page, nil
}

// StandingRequests marks, per path and as the masks beside it, the faces whose selection asks the viewer's open request or its
// joining preview: only their requests are loaded.
type StandingRequests struct {
	Page                                               bool   // the page's own faces
	Ancestors, Closest, Space, Content, Ref, Subspaces uint64 // bit 0 the face a path reaches, bit d its d-th ancestor
}

// AllAncestors asks the standing of every ancestor above a page face, as a resolved path's ancestors do.
const AllAncestors = ^uint64(1)

// AsksAncestor is whether the selection asks the viewer's standing of the ancestor depth levels above a page face.
func (s SpaceSelection) AsksAncestor(depth int) bool {
	return depth > 0 && depth < 64 && s.AncestorStanding>>depth&1 == 1
}

// childRound is the selection one more nesting of Space.subspaces is read with: its faces ask their own standing as the page's
// faces do, and none of the page's paths, which the page's own read resolved.
func (s SpaceSelection) childRound() SpaceSelection {
	s.SubspaceDepth--
	s.MembershipStatus = s.SubspaceStanding&1 == 1
	s.Requested = StandingRequests{Page: s.Requested.Subspaces&1 == 1, Subspaces: s.Requested.Subspaces >> 1}
	s.AncestorStanding, s.ClosestStanding, s.SpaceStanding, s.ContentStanding, s.RefStanding = 0, 0, 0, 0, 0
	s.SubspaceStanding >>= 1
	return s
}

// ParentStanding is whether the parent is the only ancestor asked about: the page's own read of the viewer's standing then
// covers it with the root's.
func (s SpaceSelection) ParentStanding() bool { return s.AncestorStanding == 1<<1 }
