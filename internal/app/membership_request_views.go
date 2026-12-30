package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/kind"
)

// RequestView is one request as its viewer may see it: the record, the declared events the viewer may submit
// now, and whether the viewer acts for the addressed actor (the joining preview's permission, RS-D03).
type RequestView struct {
	Record    *MembershipRequestRecord
	Events    []string
	WouldJoin []JoiningSpace // nil unless the viewer acts for the addressed actor
}

// JoiningSpace is one space the addressed actor would join; Path is its route from the platform.
type JoiningSpace struct {
	DisplayName string
	Path        []string
}

// SpaceRouteParts extends a space's parent route by its handle (entity_route_rules: an L0 by handle, then
// challenges, then opportunities at every deeper level).
func SpaceRouteParts(parent []string, handle string) []string {
	switch {
	case len(parent) == 0:
		return []string{handle}
	case len(parent) == 1:
		return append(append([]string{}, parent...), "challenges", handle)
	default:
		return append(append([]string{}, parent...), "opportunities", handle)
	}
}

type RequestViews struct {
	Requests map[uuid.UUID]*RequestView
}

// RequestViews loads the requests the viewer may READ, with one decision batch for every request and its events.
func (s *MembershipService) RequestViews(ctx context.Context, ids []uuid.UUID, details bool) (*RequestViews, error) {
	if len(ids) == 0 {
		return &RequestViews{Requests: map[uuid.UUID]*RequestView{}}, nil
	}
	records, err := s.Repository.MembershipRequestRecords(ctx, ids)
	if err != nil {
		return nil, err
	}
	return s.requestViews(ctx, records, details)
}

func (s *MembershipService) requestViews(ctx context.Context, records []*MembershipRequestRecord, details bool) (*RequestViews, error) {
	views := &RequestViews{Requests: make(map[uuid.UUID]*RequestView, len(records))}
	steps, demands, err := s.requestSteps(ctx, records, details)
	if err != nil {
		return nil, err
	}
	acting := []uuid.UUID{}
	decisions, err := s.Repository.MembershipRequestDecisions(ctx, demands)
	if err != nil {
		return nil, err
	}
	allowed := make(map[AuthorizationDemand]bool, len(decisions))
	for _, decision := range decisions {
		allowed[AuthorizationDemand{decision.Target, decision.Privilege}] = decision.Allowed
	}
	for _, record := range records {
		if !allowed[AuthorizationDemand{record.ID, AuthorizationPrivilege(credential.PrivilegeRead().String())}] {
			continue
		}
		view := &RequestView{Record: record, Events: []string{}}
		for _, step := range steps[record.ID] {
			if allowed[AuthorizationDemand{record.ID, AuthorizationPrivilege(step.Privilege)}] {
				view.Events = append(view.Events, strings.ToLower(step.Event))
			}
		}
		views.Requests[record.ID] = view
		if details && record.Actor != nil && (*record.Actor == VerdictActor(ctx) || slices.Contains(view.Events, "accept")) {
			acting = append(acting, record.ID)
		}
	}
	if len(acting) == 0 {
		return views, nil
	}
	joining, err := s.Repository.MembershipJoiningSpaces(ctx, acting)
	for _, id := range acting {
		views.Requests[id].WouldJoin = append([]JoiningSpace{}, joining[id]...)
	}
	return views, err
}

// RequestPageInput keys requests(resource | actor): exactly one of Resource and Actor.
type RequestPageInput struct {
	Resource, Actor *uuid.UUID
	State           *string
	AfterCreated    *time.Time
	AfterID         *uuid.UUID
	Limit           int32
	Total           bool // totalCount is selected: the page statement also decides every request for the readable total
}

type RequestPage struct {
	IDs     []uuid.UUID // newest first
	Views   *RequestViews
	Faces   BootDocument
	Total   int
	HasNext bool
}

type requestCursor struct {
	At time.Time `json:"at"`
	ID uuid.UUID `json:"id"`
}

// KeysetCursor is a row's keyset position, newest first: the requests and audit pages.
func KeysetCursor(at time.Time, id uuid.UUID) string {
	return encodeJSONCursor(requestCursor{At: at, ID: id})
}

func keysetAfter(after *string) (*time.Time, *uuid.UUID, error) {
	if after == nil {
		return nil, nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(*after)
	var cursor requestCursor
	if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.ID == uuid.Nil {
		return nil, nil, domain.ErrInvalid
	}
	return &cursor.At, &cursor.ID, nil
}

// RequestsPage is one page of requests the viewer may READ, newest first, under the resource's READ or, for an actor's
// requests across resources, PLATFORM_USERS_ADMIN. The page, its views and its faces read one
// snapshot.
func (s *MembershipService) RequestsPage(ctx context.Context, in RequestPageInput, first int, after *string, faces SpaceSelection) (*RequestPage, error) {
	if (in.Resource == nil) == (in.Actor == nil) {
		return nil, domain.ErrInvalid
	}
	limit, err := clampPage(&first, requestsPageLimit)
	if err != nil {
		return nil, err
	}
	in.Limit = limit
	if in.AfterCreated, in.AfterID, err = keysetAfter(after); err != nil {
		return nil, err
	}
	page := &RequestPage{}
	err = s.Repository.WithReadScope(ctx, func(ctx context.Context) error {
		admitted, total, rows, err := s.Repository.MembershipRequestsPage(ctx, in)
		switch {
		case err != nil:
			return err
		case !admitted && in.Resource != nil:
			return domain.ErrNotFound // masked, as checkVisibleAction refuses without READ
		case !admitted:
			return domain.ErrForbidden
		}
		page.Total, page.HasNext = total, len(rows) > first
		page.IDs = rows[:min(len(rows), first)]
		if page.Views, err = s.RequestViews(ctx, page.IDs, true); err != nil {
			return err
		}
		actors, resources := page.Views.Named()
		page.Faces, err = s.Boot.Faces(ctx, actors, resources, faces)
		return err
	})
	return page, err
}

// PendingMemberships is the viewer's open invitations it may accept, its own or for an actor it acts for,
// and its own open applications, with their views and every face they name.
type PendingMemberships struct {
	Invitations, Applications []uuid.UUID
	Views                     *RequestViews
	Faces                     BootDocument
}

// PendingMemberships reads both lists once per operation: one pending query, one view batch and one face page,
// however many requests and spaces (the operation memo; budgets.tsv viewer).
func (s *MembershipService) PendingMemberships(ctx context.Context, selection SpaceSelection) (*PendingMemberships, error) {
	memo := operationMemo(ctx)
	memo.mu.Lock()
	defer memo.mu.Unlock()
	if memo.pending != nil {
		return memo.pending, nil
	}
	actor := ActorFrom(ctx)
	if actor.Anonymous {
		memo.pending = &PendingMemberships{Invitations: []uuid.UUID{}, Applications: []uuid.UUID{}, Views: &RequestViews{Requests: map[uuid.UUID]*RequestView{}}, Faces: BootDocument{}}
		return memo.pending, nil
	}
	// the pending requests, their records, machines and decisions, the joining spaces and the one face page in one read
	// scope: one bound session (budgets.tsv viewer, V2PendingMemberships)
	pending, err := readDocument(ctx, s.Reader, func(ctx context.Context) (*PendingMemberships, error) {
		return s.readPending(ctx, actor, selection)
	})
	if err != nil {
		return nil, err
	}
	memo.pending = pending
	return pending, nil
}

func (s *MembershipService) readPending(ctx context.Context, actor ActorContext, selection SpaceSelection) (*PendingMemberships, error) {
	pending := &PendingMemberships{Invitations: []uuid.UUID{}, Applications: []uuid.UUID{}}
	var email *string
	if actor.VerifiedEmail != "" {
		email = &actor.VerifiedEmail
	}
	records, err := s.Repository.ViewerPendingRequests(ctx, VerdictActor(ctx), email)
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		pending.Views = &RequestViews{Requests: map[uuid.UUID]*RequestView{}}
		return pending, nil
	}
	if pending.Views, err = s.requestViews(ctx, records, true); err != nil {
		return nil, err
	}
	for _, record := range records {
		id := record.ID
		view := pending.Views.Requests[id]
		switch {
		case view == nil:
		case record.Kind == "membership_application":
			pending.Applications = append(pending.Applications, id)
		case slices.Contains(view.Events, "accept"):
			pending.Invitations = append(pending.Invitations, id)
		}
	}
	actors, resources := pending.Views.Named()
	if pending.Faces, err = s.Boot.Faces(ctx, actors, resources, selection); err != nil {
		return nil, err
	}
	return pending, nil
}

// Named are the actors and resources the views name, the one face page's ids.
func (v *RequestViews) Named() (actors, resources []uuid.UUID) {
	for _, view := range v.Requests {
		record := view.Record
		for _, actor := range []*uuid.UUID{record.Actor, &record.CreatedBy, record.DecidedBy} {
			if actor != nil {
				actors = append(actors, *actor)
			}
		}
		resources = append(resources, record.Resource) // faceBatch keeps each id once
	}
	return actors, resources
}

// Faces is the request's one face batch over the BootService's readers (faceBatch).
func (s *BootService) Faces(ctx context.Context, actors, resources []uuid.UUID, selection SpaceSelection) (BootDocument, error) {
	return faceBatch(ctx, s.Repository, s.Reader.Repository, resources, actors, selection)
}

// faceBatch is every root's D0 read: the named actors' relation rows and accounts, then ONE
// face page for the resources by id and the actor faces (readNamedFaces: an id named both ways is one row carrying both
// projections), relations and accounts placed.
func faceBatch(ctx context.Context, platform PlatformFieldReader, reader SubtreeRepository, resources, actors []uuid.UUID, selection SpaceSelection) (BootDocument, error) {
	query := SubtreeQuery{Actors: distinctFaceIDs(actors), Selection: selection}
	public, listed, err := relationQuery(ctx, platform, &query, selection.PlatformFields)
	if err != nil {
		return nil, err
	}
	accounts, err := accountRows(ctx, platform, query.Actors, listed, &query, selection)
	if err != nil {
		return nil, err
	}
	query.IDs = append(slices.Clone(resources), query.IDs...)
	headers, err := readNamedFaces(ctx, reader, query)
	if err != nil {
		return nil, err
	}
	placeRelations(headers, public)
	return headers, accounts.place(ctx, platform, headers, query.Selection, func(ctx context.Context, late SubtreeQuery) (BootDocument, error) {
		return readNamedFaces(ctx, reader, late) // as the batch reads its page; place faces the hosts its packs and hubs name
	})
}

func readNamedFaces(ctx context.Context, repository SubtreeRepository, query SubtreeQuery) (BootDocument, error) {
	query.IDs, query.Actors = distinctFaceIDs(query.IDs), distinctFaceIDs(query.Actors)
	first := len(query.IDs) + len(query.Actors)
	if first == 0 {
		return BootDocument{}, nil
	}
	var shared []uuid.UUID
	for _, id := range query.Actors {
		if slices.Contains(query.IDs, id) {
			shared = append(shared, id)
		}
	}
	if len(shared) != 0 {
		query.Actors = slices.DeleteFunc(slices.Clone(query.Actors), func(id uuid.UUID) bool { return slices.Contains(shared, id) })
		project := SpaceSelection{Fields: query.Selection.ActorFields, Facets: query.Selection.ActorFacets, Can: query.Selection.ActorFields}
		if slices.Contains(project.Can, "privileges") {
			project.Can = append(slices.Clone(project.Can), PagePrivilegeSet)
		}
		query.Selection = MergeSelections(query.Selection, project)
	}
	listing, err := repository.ReadSubtreePage(ctx, query, nil, nil, first-len(shared))
	if err != nil {
		return nil, err
	}
	for _, id := range shared {
		if face := listing.Headers[id]; face.FaceVisible() && !face.Details.IsActor {
			// The same evaluated row already carries both requested projections.
			actor := *face
			actor.Details.IsActor = true
			listing.Headers.Place(id, &actor)
		}
	}
	return listing.Headers, nil
}

func distinctFaceIDs(ids []uuid.UUID) []uuid.UUID {
	if len(ids) < 2 {
		return ids
	}
	seen := make(map[uuid.UUID]struct{}, len(ids))
	distinct := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if _, seenID := seen[id]; !seenID {
			seen[id] = struct{}{}
			distinct = append(distinct, id)
		}
	}
	return distinct
}

// MergeSelections is the one selection of a page read answering several fields.
func MergeSelections(a, b SpaceSelection) SpaceSelection {
	union := func(x, y []string) []string {
		out := slices.Clone(x)
		for _, v := range y {
			if !slices.Contains(out, v) {
				out = append(out, v)
			}
		}
		return out
	}
	merged := a
	merged.Fields, merged.Can = union(a.Fields, b.Fields), union(a.Can, b.Can)
	merged.Leads, merged.Parents, merged.Host = a.Leads || b.Leads, a.Parents || b.Parents, a.Host || b.Host
	merged.HubCurated, merged.SubspaceDepth = a.HubCurated || b.HubCurated, max(a.SubspaceDepth, b.SubspaceDepth)
	merged.ReferencePaths = union(a.ReferencePaths, b.ReferencePaths)
	if a.ActorFields != nil || b.ActorFields != nil {
		merged.ActorFields = union(append([]string{}, a.ActorFields...), b.ActorFields)
	}
	merged.Facets = mergeFacetFilters(a.Fields, b.Fields, a.Facets, b.Facets)
	merged.ActorFacets = mergeFacetFilters(a.ActorFields, b.ActorFields, a.ActorFacets, b.ActorFacets)
	// Actor.account's schedule (D0 step 2) is part of what the merged faces select
	merged.Account, merged.AccountPlans, merged.AccountID = a.Account || b.Account, a.AccountPlans || b.AccountPlans, a.AccountID || b.AccountID
	merged.AccountHost = a.AccountHost || b.AccountHost
	merged.AccountDetails = a.AccountDetails || b.AccountDetails
	merged.Hosted, merged.HostedDepth = MergeOptional(a.Hosted, b.Hosted), max(a.HostedDepth, b.HostedDepth)
	merged.OwnerAccounts = maps.Clone(a.OwnerAccounts)
	for field, owner := range b.OwnerAccounts {
		merged.OwnerAccounts = AddOwnerAccount(merged.OwnerAccounts, field, owner)
	}
	return merged
}

// MergeFaces merges into s what another selection asks of the page's faces: its fields, facets and can flags, its actor
// faces and the owner accounts they name, and the parents, leads, host, curated hub items and reference paths it needs.
// The account schedule, the relations and the page's own controls stay s's. Both hosted merges (accountRows, selectOwnerAccount) go through it, so a
// field the faces need cannot be copied at one and missed at the other (TestMergeFacesClassifiesEverySelectionField).
func (s *SpaceSelection) MergeFaces(other SpaceSelection) {
	merged := MergeSelections(*s, other)
	s.Fields, s.Facets, s.Can = merged.Fields, merged.Facets, merged.Can
	s.ActorFields, s.ActorFacets = merged.ActorFields, merged.ActorFacets
	s.Parents, s.Leads, s.Host, s.HubCurated, s.ReferencePaths, s.OwnerAccounts = merged.Parents, merged.Leads, merged.Host, merged.HubCurated, merged.ReferencePaths, merged.OwnerAccounts
	s.SubspaceDepth = merged.SubspaceDepth
}

// MergeOptional is the one selection of two optional selections (AccountSummary.hosted, an owner's account), nil when
// neither is selected.
func MergeOptional(a, b *SpaceSelection) *SpaceSelection {
	switch {
	case a != nil && b != nil:
		return new(MergeSelections(*a, *b))
	case a != nil:
		return a
	}
	return b
}

// AddOwnerAccount adds an actor field's account selection to a selection's owner accounts, merged with what is there.
func AddOwnerAccount(owners map[string]*SpaceSelection, field string, owner *SpaceSelection) map[string]*SpaceSelection {
	if owners == nil {
		owners = map[string]*SpaceSelection{}
	}
	owners[field] = MergeOptional(owners[field], owner)
	return owners
}

func mergeFacetFilters(aFields, bFields []string, a, b FacetFilters) FacetFilters {
	if slices.Contains(aFields, "facets") && len(a) == 0 || slices.Contains(bFields, "facets") && len(b) == 0 {
		return nil
	}
	return append(slices.Clone(a), b...)
}

// requestSteps keeps each request's declared client events and just the verdicts they require.
func (s *MembershipService) requestSteps(ctx context.Context, records []*MembershipRequestRecord, details bool) (map[uuid.UUID][]RequestTransition, []AuthorizationDemand, error) {
	kinds := []string{}
	for _, record := range records {
		if !slices.Contains(kinds, record.Kind) {
			kinds = append(kinds, record.Kind)
		}
	}
	var machines map[string][]RequestTransition
	if details {
		var err error
		if machines, err = s.Repository.MembershipRequestTransitions(ctx, kinds); err != nil {
			return nil, nil, err
		}
	}
	steps := make(map[uuid.UUID][]RequestTransition, len(records))
	var demands []AuthorizationDemand
	actor := ActorFrom(ctx)
	for _, record := range records {
		steps[record.ID] = slices.DeleteFunc(clientSteps(record, machines[record.Kind]), func(step RequestTransition) bool {
			return forbidsOrganizationSelfDecision(actor, record, step.Event)
		})
		privileges := []string{credential.PrivilegeRead().String()}
		for _, step := range steps[record.ID] {
			if !slices.Contains(privileges, step.Privilege) {
				privileges = append(privileges, step.Privilege)
			}
		}
		for _, privilege := range privileges {
			demands = append(demands, AuthorizationDemand{record.ID, AuthorizationPrivilege(privilege)})
		}
	}
	return steps, demands, nil
}

// clientSteps are the declared transitions from the request's state a client may submit; an effect state's
// completion is the runner's own.
func clientSteps(record *MembershipRequestRecord, transitions []RequestTransition) []RequestTransition {
	handler, hasEffect := kind.Membership(record.Kind)
	steps := []RequestTransition{}
	for _, t := range transitions {
		if t.From == record.State && (!hasEffect || t.From != handler.State() || t.Event != handler.Completion()) {
			steps = append(steps, t)
		}
	}
	return steps
}
