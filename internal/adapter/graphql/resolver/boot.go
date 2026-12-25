package resolver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/99designs/gqlgen/graphql"

	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *queryResolver) Config(ctx context.Context) (*model.Config, error) {
	doc, err := r.Svc.Config.Config(ctx)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	var result model.Config
	if err := json.Unmarshal(b, &result); err != nil {
		return nil, fmt.Errorf("config response: %w", err)
	}
	for i, kind := range doc.NotificationKinds {
		result.NotificationKinds[i].ChannelDebounce = kind.Debounce
	}
	return &result, nil
}

func (r *queryResolver) Node(ctx context.Context, id uuid.UUID) (model.Node, error) {
	operation, selections := graphql.GetOperationContext(ctx), graphql.GetFieldContext(ctx).Field.Selections
	selection := nodeSelection(operation, selections)
	selection.UserCredentialFields = actorFields(operation, selections, "Node", "Actor", "User")
	if err := selectCardResponses(ctx, selections, &selection); err != nil {
		return nil, err
	}
	n, headers, err := r.Svc.Boot.Node(ctx, id, selection)
	if err != nil {
		return nil, err
	}
	return boundedNode(operation, selections, n, headers)
}

func (r *queryResolver) Resolve(ctx context.Context, raw string) (*model.ResolveResult, error) {
	field := graphql.GetFieldContext(ctx).Field
	operation := graphql.GetOperationContext(ctx)
	var nodes, actorNodes, rowNodes ast.SelectionSet
	var gated []string
	nodeFields := map[string]ast.SelectionSet{}
	for _, part := range graphql.CollectFields(operation, field.Selections, nil) {
		switch part.Name {
		case "homepage":
			nodeFields[part.Name] = part.Selections
			nodes, rowNodes = append(nodes, part.Selections...), append(rowNodes, part.Selections...)
		case "space":
			nodeFields[part.Name] = part.Selections
			nodes, gated = append(nodes, part.Selections...), append(gated, part.Name)
		case "ancestors", "closestReadable":
			gated = append(gated, part.Name)
			fallthrough
		case "node":
			nodes = append(nodes, part.Selections...)
			actorNodes = append(actorNodes, part.Selections...)
			nodeFields[part.Name] = append(nodeFields[part.Name], part.Selections...)
			if part.Name == "node" {
				rowNodes = append(rowNodes, part.Selections...)
			}
		}
	}
	selection := spaceSelection(operation, nodes)
	// the path decides who asks: the resolved node's own selection asks of the page faces, an ancestors selection of every
	// ancestor above them, and closestReadable and space of the one face each picks out of the chain
	composeResolved(&selection, standingAsks(operation, rowNodes), standingAsks(operation, nodeFields["ancestors"]),
		standingAsks(operation, nodeFields["closestReadable"]), standingAsks(operation, nodeFields["space"]))
	selectActorFace(operation, actorNodes, &selection)
	selectPageMembership(operation, actorNodes, &selection) // an organization's flags need its standing, as node(id) reads them
	if err := selectCardResponses(ctx, nodeFields["node"], &selection); err != nil {
		return nil, err
	}
	selection.Fields = append(selection.Fields, gated...)
	selection.Parents = selection.Parents || len(gated) > 0
	resolved, err := r.Svc.Boot.ResolveSpace(ctx, raw, selection)
	if err != nil {
		return nil, err
	}
	return projectResolution(operation, nodeFields, resolved)
}

func projectResolution(operation *graphql.OperationContext, selected map[string]ast.SelectionSet, resolved *app.BootResolution) (*model.ResolveResult, error) {
	result := &model.ResolveResult{MatchedPrefix: resolved.MatchedPrefix, Remainder: resolved.Remainder, State: model.ResolveState(resolved.State), Ancestors: []model.Node{}}
	var err error
	if fields := selected["node"]; len(fields) != 0 {
		result.Node, err = boundedNode(operation, fields, resolved.Node, resolved.Headers)
		if err != nil {
			return nil, err
		}
	}
	if fields := selected["ancestors"]; len(fields) != 0 {
		for _, ancestor := range resolved.Ancestors {
			node, err := boundedNode(operation, fields, ancestor, resolved.Headers)
			if err != nil {
				return nil, err
			}
			result.Ancestors = append(result.Ancestors, node)
		}
	}
	if fields := selected["closestReadable"]; len(fields) != 0 {
		result.ClosestReadable, err = boundedNode(operation, fields, resolved.ClosestReadable, resolved.Headers)
		if err != nil {
			return nil, err
		}
	}
	if resolved.Space != nil && len(selected["space"]) != 0 {
		result.Space = bootSpace(resolved.Space, resolved.Headers)
	}
	if resolved.Homepage != nil && len(selected["homepage"]) != 0 {
		result.Homepage = bootHub(resolved.Homepage, resolved.Headers)
	}
	return result, nil
}

// Spaces uses the same filter and cursor scope as the operation preflight.
func (r *queryResolver) Spaces(ctx context.Context, filter *model.SpaceFilter, order *model.SpaceOrder, first *int, after *string) (*model.SpaceConnection, error) {
	if filter == nil {
		filter = &model.SpaceFilter{}
	}
	parent, statuses := uuid.Nil, make([]string, len(filter.Status))
	if filter.Parent != nil {
		parent = *filter.Parent
	}
	for i, status := range filter.Status {
		statuses[i] = string(status)
	}
	membership := filter.Membership != nil && *filter.Membership
	includeChildren := filter.IncludeChildren != nil && *filter.IncludeChildren
	newest := order != nil && *order == model.SpaceOrderNewest
	return r.spacesList(ctx, spacesQuery(graphql.GetOperationContext(ctx), parent, filter.Account, filter.AccountOf, statuses, membership, includeChildren, newest, filter.MostActiveDays, filter.Public,
		graphql.GetFieldContext(ctx).Field.Selections), first, after)
}

func (r *Resolver) Space() generated.SpaceResolver { return &spaceResolver{r} }

type spaceResolver struct{ *Resolver }

func (r *spaceResolver) Curated(_ context.Context, obj *model.Space) ([]model.CuratedItem, error) {
	return curatedItems(obj.Document[obj.ID], obj.Document)
}

func curatedItems(header *app.NodeHeader, document app.BootDocument) ([]model.CuratedItem, error) {
	if !header.Details.CuratedConfigured {
		if header.Type == "innovation_hub" {
			return nil, nil
		}
		return nil, fmt.Errorf("curated declaration: %w", domain.ErrInvalid)
	}
	items := make([]model.CuratedItem, 0, len(header.Details.Curated))
	for _, reference := range header.Details.Curated {
		target := document[reference.TargetID]
		node, err := bootNode(target, document)
		if err != nil {
			return nil, err
		}
		items = append(items, model.CuratedItem{Role: reference.Role, SortOrder: reference.SortOrder, Node: node})
	}
	return items, nil
}

// Subspaces lists the children the reader's faces show, in the listed order, then cuts the list to first.
func (r *spaceResolver) Subspaces(_ context.Context, obj *model.Space, first *int) ([]model.Space, error) {
	limit := 60
	if first != nil {
		limit = *first
	}
	if limit < 0 || limit > app.MaxSubspaces {
		return nil, domain.ErrInvalid
	}
	children := bootSpaceFaces(obj.Document[obj.ID].ChildIDs, obj.Document)
	return children[:min(limit, len(children))], nil
}

func bootNode(n *app.NodeHeader, headers map[uuid.UUID]*app.NodeHeader) (model.Node, error) {
	return bootNodeWithParents(n, headers, nil)
}

func bootNodeWithParents(n *app.NodeHeader, headers map[uuid.UUID]*app.NodeHeader, parents map[uuid.UUID]*model.Space) (model.Node, error) {
	if n == nil {
		return nil, nil
	}
	if catalogue, ok := catalogueNodes[n.Type]; ok {
		return catalogue(n, headers), nil
	}
	switch n.Type {
	case "document":
		return bootDocument(n, headers)
	case "post":
		return bootPost(n, headers)
	case "space":
		if n.Handle == nil || n.Kind == nil || n.Details.Depth == nil {
			return nil, domain.ErrUnavailable
		}
		return bootSpaceWith(n, headers, parents), nil
	case "template":
		return bootTemplate(n, headers)
	case "room":
		if n.FaceVisible() {
			return bootWalkedRoom(n), nil
		}
	case "user", "organization", "virtual_contributor":
		return bootActor(n, headers), nil
	default:
		if n.Details.IsActor {
			return bootActor(n, headers), nil
		}
	}
	return bootForumNode(n, headers)
}

// catalogueNodes are the catalogue items' faces (013): packs and hubs.
var catalogueNodes = map[string]func(*app.NodeHeader, app.BootDocument) model.Node{
	"innovation_pack": func(n *app.NodeHeader, headers app.BootDocument) model.Node { return bootPack(n, headers) },
	"innovation_hub":  func(n *app.NodeHeader, headers app.BootDocument) model.Node { return bootHub(n, headers) },
}

// bootPack is the pack face; its links are the pack page's references at READ, as a space's.
func bootPack(n *app.NodeHeader, headers app.BootDocument) *model.InnovationPack {
	pack := &model.InnovationPack{ID: n.ID, EntityType: n.Type, URL: bootURL(n, headers), About: bootAbout(n), Tags: orEmpty(n.Tags),
		Host: actorFace(n.Details.HostID, headers), TemplateCount: n.Details.TemplateCount, Header: n, Promote: n.Promote,
		Listed: n.Listed, SearchVisibility: searchVisibility(n), Links: catalogueLinks(n)}
	return pack
}

// bootHub is the hub face, the pack's shared catalogue fields and its subdomain.
func bootHub(n *app.NodeHeader, headers app.BootDocument) *model.InnovationHub {
	var selection *model.HubSelection
	if source := n.Details.HubSelection; source != nil {
		selection = &model.HubSelection{Mode: model.HubSelectionMode(strings.ToUpper(source.Mode))}
		if source.StatusFilter != nil {
			selection.StatusFilter = make([]model.SpaceStatus, 0, len(source.StatusFilter))
		}
		for _, status := range source.StatusFilter {
			selection.StatusFilter = append(selection.StatusFilter, model.SpaceStatus(strings.ToUpper(status)))
		}
	}
	return &model.InnovationHub{ID: n.ID, EntityType: n.Type, URL: bootURL(n, headers), About: bootAbout(n), Tags: orEmpty(n.Tags),
		Host: actorFace(n.Details.HostID, headers), Header: n, Listed: n.Listed, SearchVisibility: searchVisibility(n),
		Subdomain: n.Details.Subdomain, Links: catalogueLinks(n), Selection: selection, Document: headers}
}

func catalogueLinks(n *app.NodeHeader) []model.Link {
	if meta := n.Details.Meta; meta != nil && meta.Links != nil {
		return bootLinks(meta.Links)
	}
	return nil
}

func genericNode(n *app.NodeHeader) model.Node {
	if !n.FaceVisible() {
		return nil
	}
	return &model.GenericNode{ID: n.ID, EntityType: n.Type, Kind: n.Kind, About: bootAbout(n), Privileges: orEmpty(n.Privileges)}
}

func bootWalkedRoom(n *app.NodeHeader) *model.Room {
	room := &model.Room{ID: n.ID, EntityType: n.Type, Header: n, Can: &model.RoomCan{Header: n}}
	if summary := n.Details.Room; summary != nil {
		room.Kind = model.RoomKind(strings.ToUpper(summary.Kind))
		room.MessageCount, room.LastMessageAt = summary.MessageCount, summary.LastMessageAt
	}
	return room
}

func bootURL(n *app.NodeHeader, headers map[uuid.UUID]*app.NodeHeader) *string {
	return n.URL(headers)
}

func bootAbout(n *app.NodeHeader) *model.About {
	if meta := n.Details.Meta; meta != nil {
		return formatAbout(meta)
	}
	if n.DisplayName == nil {
		return nil
	}
	return &model.About{DisplayName: n.DisplayName, Tagline: n.Tagline, FacetValues: []model.AboutFacet{}}
}

func formatAbout(meta *app.Meta) *model.About {
	result := &model.About{DisplayName: meta.DisplayName, Tagline: meta.Tagline, Description: meta.Description,
		Location: meta.Location, FacetValues: make([]model.AboutFacet, 0, len(meta.Facets))}
	for _, f := range meta.Facets {
		result.FacetValues = append(result.FacetValues, model.AboutFacet{Namespace: f.Namespace, Name: f.Name, Value: f.Value})
	}
	return result
}

func (r *queryResolver) ReadMeta(ctx context.Context, ids []uuid.UUID) ([]model.ReadMetaEntry, error) {
	operation, selection := graphql.GetOperationContext(ctx), graphql.GetFieldContext(ctx).Field.Selections
	var fields []string
	var filters app.FacetFilters
	for _, entry := range graphql.CollectFields(operation, selection, []string{"ReadMetaEntry"}) {
		if entry.Name == "meta" {
			filters = append(filters, aboutFacetFilters(operation, entry.Selections)...)
			for _, field := range graphql.CollectFields(operation, entry.Selections, []string{"About"}) {
				if !strings.HasPrefix(field.Name, "__") {
					fields = append(fields, field.Name)
				}
			}
		}
	}
	meta, err := r.Svc.Subtree.ReadMeta(ctx, ids, fields, filters...)
	if err != nil {
		return nil, err
	}
	rows := make([]model.ReadMetaEntry, 0, len(meta))
	for _, id := range ids {
		if value := meta[id]; value != nil {
			rows = append(rows, model.ReadMetaEntry{ID: id, Meta: formatAbout(value)})
		}
	}
	return rows, nil
}

func bootSpace(n *app.NodeHeader, headers map[uuid.UUID]*app.NodeHeader) *model.Space {
	return bootSpaceWith(n, headers, nil)
}

// bootSpaceWith builds one card; parents, when given, memoises the parent models a page's siblings share, built once per page.
func bootSpaceWith(n *app.NodeHeader, headers map[uuid.UUID]*app.NodeHeader, parents map[uuid.UUID]*model.Space) *model.Space {
	address := bootURL(n, headers)
	var audience *model.Audience
	if n.Details.Audience != "" {
		value := model.Audience(n.Details.Audience)
		audience = &value
	}
	var sortOrder *int
	if n.SortOrder != nil {
		value := int(*n.SortOrder)
		sortOrder = &value
	}
	can := &model.SpaceCan{Header: n}
	membership := &model.Membership{Roles: n.Details.Roles, SpaceID: n.ID, Header: n, Document: headers}
	result := &model.Space{EntityType: n.Type, VideoCallURL: n.Details.VideoCallURL, Document: headers, ID: n.ID, URL: address, CreatedAt: n.CreatedAt, About: bootAbout(n), Tags: n.Tags, Audience: audience, IsContentPublic: n.Details.IsContentPublic, Pinned: n.Pinned, SortOrder: sortOrder, Can: can, MemberCount: &n.Details.MemberCount, Membership: membership, Entitlements: bootEntitlements(n.SpaceEntitlements), PlanAssignments: bootPlanAssignments(n.SpacePlanAssignments)}
	if meta := n.Details.Meta; meta != nil && meta.Links != nil {
		result.Links = bootLinks(meta.Links)
	}
	result.ActivityScore, result.Promote = n.Details.ActivityScore, n.Promote
	if storage := n.Details.Storage; storage != nil {
		result.Storage = &model.StorageSummary{UsedBytes: storage.Used, QuotaBytes: storage.Quota, MaxFileSize: storage.BucketMax,
			AllowedMimeTypes: orEmpty(storage.BucketMIME), Can: &model.StorageCan{Upload: storage.Writable}}
	}
	if n.Details.Settings != nil {
		result.Settings = n.Details.Settings
	}
	result.Guidelines, result.ApplicationForm = n.Details.Guidelines, n.Details.ApplicationForm
	result.Classifications = bootClassifications(n)
	result.Parent, result.Depth = bootSpaceParent(n, headers, parents)
	if n.Details.Depth != nil {
		result.Depth = *n.Details.Depth
	}
	result.Leads = bootSpaceLeads(n, headers)
	result.Subdomain = n.Details.Subdomain
	if policy := n.Details.StagePolicy; policy != nil {
		result.StagePolicy = &model.StagePolicy{Min: policy.Min, Max: policy.Max, ProtectedFirst: policy.ProtectedFirst}
	}
	for _, stage := range n.Details.Stages {
		value := model.Stage{ID: stage.ID, Name: stage.Name, Description: stage.Description, SortOrder: stage.SortOrder, Settings: stage.Settings, DefaultTemplateID: n.StageDefaults[stage.ID], Document: headers}
		result.Stages = append(result.Stages, value)
		if stage.Current {
			result.CurrentStage = &value
		}
	}
	result.Host = actorFace(n.Details.HostID, headers)
	return result
}

// actorFace is a referenced actor (a space's or pack's host, a pack template's provider) under the one disclosure rule:
// READ_META alone serves its face card, the fields beyond the face stay READ-gated; neither privilege nor the caller's own
// identity is no actor (anonymous holds READ_META on user #20 and virtual_contributor #283, as legacy
// showed the provider on /innovation-library and /innovation-packs).
func actorFace(id *uuid.UUID, headers app.BootDocument) model.Actor {
	if id == nil {
		return nil
	}
	if face := headers.Actor(*id); face != nil && (face.FaceVisible() || face.OwnIdentity) {
		return bootActor(face, headers)
	}
	return nil
}

func bootSpaceParent(n *app.NodeHeader, headers map[uuid.UUID]*app.NodeHeader, parents map[uuid.UUID]*model.Space) (*model.Space, int) {
	if n.ParentID == nil {
		return nil, 0
	}
	parent := headers[*n.ParentID]
	if parent == nil || parent.Type != "space" {
		return nil, 0
	}
	depth := 0
	for current := parent; current != nil && current.Type == "space"; {
		depth++
		if current.ParentID == nil {
			break
		}
		current = headers[*current.ParentID]
	}
	if !parent.FaceVisible() {
		return nil, depth
	}
	if built, ok := parents[parent.ID]; ok {
		return built, depth
	}
	built := bootSpaceWith(parent, headers, parents)
	if parents != nil {
		parents[parent.ID] = built
	}
	return built, depth
}

func bootEntitlements(rows []app.SpaceEntitlement) []model.Entitlement {
	result := make([]model.Entitlement, len(rows))
	for i, e := range rows {
		var limit, usage *int
		if e.Quantity != nil {
			v := int(*e.Quantity)
			limit = &v
		}
		if e.Usage != nil {
			v := int(*e.Usage)
			usage = &v
		}
		result[i] = model.Entitlement{Name: e.Name, Limit: limit, Usage: usage}
	}
	return result
}

func bootPlanAssignments(rows []app.SpacePlanAssignment) []model.PlanAssignment {
	result := make([]model.PlanAssignment, len(rows))
	for i, row := range rows {
		plan := mapAppPlan(row.Plan)
		result[i] = model.PlanAssignment{
			ID:          row.ID,
			Plan:        &plan,
			AssignedAt:  row.AssignedAt,
			ExpiresAt:   row.ExpiresAt,
			ExternalRef: row.ExternalRef,
		}
	}
	return result
}

func bootActor(n *app.NodeHeader, headers map[uuid.UUID]*app.NodeHeader) interface {
	model.Actor
	model.Node
} {
	about := bootAbout(n)
	var address *string
	if n.CanReadField("url") {
		address = bootURL(n, headers)
	}
	if n.Details.ParkedFrom != "" {
		return bootParkedActor(n, about)
	}
	switch concreteActor(n.Type, "") {
	case "Agent":
		return bootAgent(n, address, headers)
	case "Organization":
		return bootOrganization(n, about, address, headers)
	case "User":
		return bootUser(n, about, address, headers)
	default:
		if n.Details.HandlePolicy != "minted" && !n.Details.BootSupported {
			address = nil
		}
		settings, prefs := bootActorPreferences(n)
		return &model.GenericActor{ID: n.ID, EntityType: n.Type, ActorType: n.Type, About: about, URL: address, Can: bootActorCan(n), Settings: settings, NotificationPrefs: prefs}
	}
}

func bootActorPreferences(n *app.NodeHeader) (settings, prefs any) {
	if n.CanReadField("settings") {
		settings = n.Details.Settings
	}
	if n.CanReadField("notificationPrefs") {
		prefs = n.Details.NotificationPrefs
	}
	return settings, prefs
}

func bootOrganization(n *app.NodeHeader, about *model.About, address *string, document app.BootDocument) *model.Organization {
	settings, prefs := bootActorPreferences(n)
	org := &model.Organization{EntityType: n.Type, ID: n.ID, ActorType: n.Type, URL: address, About: about,
		Tags: []string{}, Capabilities: []string{}, Links: []model.Link{}, Can: bootActorCan(n), Header: n, Document: document, Settings: settings, NotificationPrefs: prefs}
	if n.Handle != nil {
		org.Handle = *n.Handle
	}
	org.ApplicationForm = n.Details.ApplicationForm
	if n.Details.PageMembership != nil && n.CanReadField("membership.status") {
		org.Membership = &model.Membership{Roles: orEmpty(n.Details.Roles), SpaceID: n.ID, Header: n, Document: document}
	}
	if n.CanReadField("tags") && n.Tags != nil {
		org.Tags = n.Tags
	}
	if p := n.Details.PublicActor; p != nil {
		organizationDetails(p.Values, org)
	}
	ad := n.Details.Actor
	if ad == nil {
		return org
	}
	if id := ad.Identity; id != nil {
		copyOrganizationIdentity(n, id, org)
	}
	if n.CanReadField("capabilities") {
		org.Capabilities = orEmpty(ad.Capabilities)
	}
	if n.CanReadField("links") {
		org.Links = bootLinks(ad.Links)
	}
	return org
}

// organizationDetails maps the detail values the relation statement read under each field's privilege; a
// refused field is absent and answers null, a refused capabilities [].
func organizationDetails(values map[string][]string, org *model.Organization) {
	first := func(name string) *string {
		if v := values[name]; len(v) > 0 {
			return &v[0]
		}
		return nil
	}
	org.LegalName, org.Domain, org.Website, org.ContactEmail = first("legalName"), first("domain"), first("website"), first("contactEmail")
	org.Verification = publicOrganizationVerification(first("verification"))
	if v, ok := values["capabilities"]; ok {
		org.Capabilities = v
	}
}

// copyOrganizationIdentity copies each identity field under its own declared privilege.
func copyOrganizationIdentity(n *app.NodeHeader, id *app.ActorIdentity, org *model.Organization) {
	if n.CanReadField("legalName") {
		org.LegalName = id.LegalName
	}
	if n.CanReadField("domain") {
		org.Domain = id.Domain
	}
	if n.CanReadField("website") {
		org.Website = id.Website
	}
	if n.CanReadField("verification") && id.Verification != nil {
		org.Verification = publicOrganizationVerification(id.Verification)
	}
}

var organizationVerificationSpellings = map[model.VerificationState]string{
	model.VerificationStatePending:  "verification_pending",
	model.VerificationStateVerified: "manually_verified",
}

func publicOrganizationVerification(value *string) *model.VerificationState {
	if value == nil {
		return nil
	}
	for state, storage := range organizationVerificationSpellings {
		if storage == *value {
			return &state
		}
	}
	state := model.VerificationState(strings.ToUpper(*value))
	return &state
}

func bootUser(n *app.NodeHeader, about *model.About, address *string, document app.BootDocument) *model.User {
	settings, prefs := bootActorPreferences(n)
	user := &model.User{EntityType: n.Type, ID: n.ID, ActorType: n.Type, URL: address, About: about,
		Skills: []string{}, Keywords: []string{}, Links: []model.Link{}, Can: bootActorCan(n), Header: n, Document: document, Settings: settings, NotificationPrefs: prefs}
	if n.Handle != nil {
		user.Handle = *n.Handle
	}
	if credentials := n.Details.ViewerCredentials; credentials != nil {
		user.CredentialTypes, user.OidcProviders = credentials.CredentialTypes, credentials.OIDCProviders
	}
	// the relation statement's value under its read field's privilege: absent when refused (null), [] when none is enabled
	if p := n.Details.PublicActor; p != nil {
		if v, ok := p.Values[app.DetailReadField("assistantCapabilities")]; ok {
			user.AssistantCapabilities = orEmpty(v)
		}
	}
	ad := n.Details.Actor
	if ad == nil {
		return user
	}
	if id := ad.Identity; id != nil {
		if n.CanReadField("firstName") {
			user.FirstName = id.FirstName
		}
		if n.CanReadField("lastName") {
			user.LastName = id.LastName
		}
		if n.CanReadField("email") {
			user.Email = id.Email
		}
		if n.CanReadField("phone") {
			user.Phone = id.Phone
		}
	}
	if n.CanReadField("skills") {
		user.Skills = orEmpty(ad.Skills)
	}
	if n.CanReadField("keywords") {
		user.Keywords = orEmpty(ad.Keywords)
	}
	if n.CanReadField("links") {
		user.Links = bootLinks(ad.Links)
	}
	return user
}

func bootActorCan(n *app.NodeHeader) *model.ActorCan {
	return &model.ActorCan{Header: n}
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func bootLinks(links []app.ActorLink) []model.Link {
	result := make([]model.Link, 0, len(links))
	for _, l := range links {
		m := model.Link{ID: l.ID, Role: l.Role, URI: l.URI, Title: l.Title, Description: l.Description, SortOrder: l.SortOrder}
		if l.File != nil {
			m.File = FileModel(l.File.ID, l.File.Mime, l.File.Size)
		}
		result = append(result, m)
	}
	return result
}

// Library reads the template library and the catalogues' own lists.
func (r *queryResolver) Library(ctx context.Context, filter model.LibraryFilter, first *int, after *string) (*model.NodeConnection, error) {
	if filter.ItemType != model.LibraryItemTypeTemplate {
		return r.libraryCatalogue(ctx, filter, first, after)
	}
	n := 20
	if first != nil {
		n = *first
	}
	query := app.TemplateQuery{Scope: filter.Scope, Kinds: templateKinds(filter.Kinds...), Terms: filter.Terms}
	page, err := r.Svc.Boot.Templates(ctx, query, &n, after, spaceSelection(graphql.GetOperationContext(ctx), connectionNodes(ctx)))
	if err != nil {
		return nil, err
	}
	result := &model.NodeConnection{TotalCount: page.Total, Edges: []model.NodeEdge{}, PageInfo: &model.PageInfo{HasNextPage: page.HasNext, HasPreviousPage: page.HasPrevious}}
	for i, id := range page.IDs {
		template, err := bootTemplate(page.Headers[id], page.Headers)
		if err != nil {
			return nil, err
		}
		result.Edges = append(result.Edges, model.NodeEdge{Node: template, Cursor: page.Cursor(i)})
	}
	if len(result.Edges) > 0 {
		result.PageInfo.StartCursor = &result.Edges[0].Cursor
		result.PageInfo.EndCursor = &result.Edges[len(result.Edges)-1].Cursor
	}
	return result, nil
}

func (r *queryResolver) Templates(ctx context.Context, scope uuid.UUID, kind *model.TemplateKind) ([]model.Template, error) {
	query := app.TemplateQuery{Scope: &scope}
	if kind != nil {
		query.Kinds = templateKinds(*kind)
	}
	page, err := r.Svc.Boot.Templates(ctx, query, nil, nil, spaceSelection(graphql.GetOperationContext(ctx), graphql.GetFieldContext(ctx).Field.Selections))
	if err != nil {
		return nil, err
	}
	result := make([]model.Template, 0, len(page.IDs))
	for _, id := range page.IDs {
		template, err := bootTemplate(page.Headers[id], page.Headers)
		if err != nil {
			return nil, err
		}
		result = append(result, *template)
	}
	return result, nil
}

func (r *queryResolver) TemplateDefaults(ctx context.Context, scope uuid.UUID) ([]model.TemplateDefault, error) {
	selections := ast.SelectionSet{}
	for _, field := range graphql.CollectFields(graphql.GetOperationContext(ctx), graphql.GetFieldContext(ctx).Field.Selections, nil) {
		if field.Name == "template" {
			selections = append(selections, field.Selections...)
		}
		if field.Name == "stage" {
			for _, stageField := range graphql.CollectFields(graphql.GetOperationContext(ctx), field.Selections, nil) {
				if stageField.Name == "defaultTemplate" {
					selections = append(selections, stageField.Selections...)
				}
			}
		}
	}
	defaults, headers, err := r.Svc.Boot.TemplateDefaults(ctx, scope, spaceSelection(graphql.GetOperationContext(ctx), selections))
	if err != nil {
		return nil, err
	}
	result := make([]model.TemplateDefault, 0, len(defaults))
	for _, d := range defaults {
		v := model.TemplateDefault{Slot: d.Slot}
		if d.TemplateID != nil {
			if v.Template, err = bootTemplate(headers[*d.TemplateID], headers); err != nil {
				return nil, err
			}
		}
		if d.StageID != nil && d.StageName != nil {
			v.Stage = &model.Stage{ID: *d.StageID, Name: *d.StageName, DefaultTemplate: v.Template}
		}
		result = append(result, v)
	}
	return result, nil
}

func templateKinds(kinds ...model.TemplateKind) []string {
	if len(kinds) == 0 {
		return nil // no kind filter is every kind (legacy library.service.ts:250-252 at 77fb57b60)
	}
	result := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		result = append(result, strings.ToLower(string(kind)))
	}
	return result
}

// bootTemplate maps a template the shared reader answered: its body by the body's own verdict (a space template's body
// space by its face; a post template's body post by its READ, as the Post face), its provider as a space's host (READ,
// or the caller's own identity).
func bootTemplate(n *app.NodeHeader, headers app.BootDocument) (*model.Template, error) {
	t := &model.Template{ID: n.ID, EntityType: n.Type, URL: bootURL(n, headers), ScopeID: *n.ParentID, Document: headers, About: bootAbout(n), Tags: orEmpty(n.Tags)}
	if n.Handle != nil {
		t.Handle = *n.Handle
	}
	if n.Details.TemplateKind != nil {
		t.Kind = model.TemplateKind(strings.ToUpper(*n.Details.TemplateKind))
	}
	t.Settings = map[string]any{}
	if n.Template != nil && n.CanReadField("settings") {
		t.Settings = n.Template.Settings
	}
	t.Ready = n.Template != nil && n.CanReadField("ready") && n.Template.Ready
	t.Documents = make([]model.Document, 0, len(n.TemplateDocuments))
	for _, row := range n.TemplateDocuments {
		document, err := templateDocument(row.Header, row.Headers)
		if err != nil {
			return nil, err
		}
		t.Documents = append(t.Documents, *document)
	}
	var err error
	if n.Details.BodyID != nil {
		if t.Body, err = bootTemplateBody(headers[*n.Details.BodyID], headers); err != nil {
			return nil, err
		}
	} else if sets := n.Details.Meta.ChoiceSets("core", "classification"); t.Kind == model.TemplateKindClassification && len(sets) != 0 && n.CanReadField("body") {
		view := classificationView(sets[0].ChoiceSet, 0) // the template's one choice set, nothing selected
		t.Body = &view
	}
	t.Provider = actorFace(n.Details.ProviderID, headers)
	return t, nil
}

func bootTemplateBody(body *app.NodeHeader, headers app.BootDocument) (model.Node, error) {
	switch {
	case body.Has("READ") && body.Type == "post":
		return bootPost(body, headers)
	case body.Has("READ") && body.Type == "document":
		return templateDocument(body, headers)
	case body.FaceVisible() && body.Type == "space":
		return bootSpace(body, headers), nil
	default:
		return nil, nil
	}
}

func (r *mutationResolver) InspectAccess(ctx context.Context, actor, target uuid.UUID) (*model.AccessInspection, error) {
	if err := mounted(r.Svc.Ops); err != nil {
		return nil, err
	}
	var selection app.AccessInspectionSelection
	for _, field := range graphql.CollectFieldsCtx(ctx, nil) {
		selection.Privileges = selection.Privileges || field.Name == "privileges"
		selection.Proofs = selection.Proofs || field.Name == "proofs"
	}
	doc, err := r.Svc.Ops.InspectAccess(ctx, actor, target, selection)
	if err != nil {
		return nil, err
	}
	result := &model.AccessInspection{Actor: doc.Actor, Target: doc.Target,
		Privileges: make([]string, 0, len(doc.Privileges)), Proofs: make([]model.AuthorizationProof, 0, len(doc.Proofs))}
	for _, privilege := range doc.Privileges {
		result.Privileges = append(result.Privileges, string(privilege))
	}
	for _, proof := range doc.Proofs {
		result.Proofs = append(result.Proofs, model.AuthorizationProof{
			GrantID: proof.GrantID, Criterion: proof.Criterion, Origin: proof.Origin,
			Privilege: string(proof.Privilege), Path: proof.Path, BasePrivilege: string(proof.BasePrivilege), ImplicationID: proof.ImplicationID,
		})
	}
	if doc.SubjectReason != nil {
		reason := model.AccessInspectionReason(*doc.SubjectReason)
		result.SubjectReason = &reason
	}
	return result, nil
}

// composeResolved sets a resolved path's asks from the selections of its parts: the resolved node's own selection asks of the page
// faces, an ancestors selection of every ancestor above them, and closestReadable and space of the one face each picks out of
// the chain, each with the asks it makes through paths of its own.
func composeResolved(selection *app.SpaceSelection, rows, ancestors, closest, containing app.SpaceSelection) {
	selection.MembershipStatus, selection.AncestorStanding, selection.SpaceStanding = rows.MembershipStatus, rows.AncestorStanding, rows.SpaceStanding
	selection.ContentStanding, selection.RefStanding, selection.Requested = rows.ContentStanding, rows.RefStanding, rows.Requested
	selection.SubspaceStanding = rows.SubspaceStanding
	if rowStanding(ancestors) != 0 { // the ancestors' own faces, not the structural faces they reach
		selection.AncestorStanding |= app.AllAncestors
		if rowRequests(ancestors) != 0 {
			selection.Requested.Ancestors |= app.AllAncestors
		}
	}
	mergeNested(selection, ancestors)
	selection.ClosestStanding |= rowStanding(closest)
	selection.Requested.Closest |= rowRequests(closest)
	mergeNested(selection, closest)
	selection.SpaceStanding |= rowStanding(containing)
	selection.Requested.Space |= rowRequests(containing)
	mergeNested(selection, containing)
}

// mergeNested adds the asks that a selection under closestReadable or space makes through paths of its own.
func mergeNested(selection *app.SpaceSelection, under app.SpaceSelection) {
	selection.SpaceStanding |= under.SpaceStanding
	selection.ContentStanding |= under.ContentStanding
	selection.RefStanding |= under.RefStanding
	selection.SubspaceStanding |= under.SubspaceStanding
	selection.Requested.Subspaces |= under.Requested.Subspaces
	selection.Requested.Space |= under.Requested.Space
	selection.Requested.Content |= under.Requested.Content
	selection.Requested.Ref |= under.Requested.Ref
}
