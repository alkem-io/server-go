package resolver

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *queryResolver) Subtree(ctx context.Context, root uuid.UUID, maxDepth int, includeRoot *bool, types, kinds, kindTypes, stopAt []string, first *int, after *string) (*model.NodeConnection, error) {
	query := app.SubtreeQuery{Root: root, IncludeRoot: includeRoot != nil && *includeRoot,
		RequireRoot: true, Types: types, Kinds: kinds, StopAt: stopAt}
	if kindTypes != nil {
		query.KindTypes = &kindTypes
	}
	return r.nodeConnection(ctx, query, maxDepth, first, app.SubtreeListLimit, after)
}

func (r *queryResolver) Walk(ctx context.Context, root uuid.UUID, types []string, maxDepth, first *int, after *string) (*model.NodeConnection, error) {
	depth := 1<<31 - 1 // an omitted depth leaves F2's walk and visit budget in charge
	if maxDepth != nil {
		depth = *maxDepth
	}
	return r.nodeConnection(ctx, app.SubtreeQuery{Root: root, RequireRoot: true, Types: types, WelcomeOnly: true}, depth, first, app.WalkListLimit, after)
}

// nodeConnection is a subtree or walk page of first rows, at most the list's own maximum.
func (r *queryResolver) nodeConnection(ctx context.Context, query app.SubtreeQuery, maxDepth int, first *int, maxFirst int, after *string) (*model.NodeConnection, error) {
	if maxDepth < 0 || maxDepth > 1<<31-1 {
		return nil, domain.ErrInvalid
	}
	size := maxFirst
	if first != nil {
		size = *first
	}
	operation := graphql.GetOperationContext(ctx)
	nodes := connectionNodes(ctx)
	query.MaxDepth, query.Selection = int32(maxDepth), spaceSelection(operation, nodes...)
	if slices.ContainsFunc(fragmentTypes(operation, nodes...), func(name string) bool {
		return slices.Contains(actorTypes, name) && name != "Node"
	}) {
		query.Selection = nodeSelection(operation, nodes...)
	}
	if err := selectCardResponses(ctx, nodes, &query.Selection); err != nil {
		return nil, err
	}
	page, err := r.Svc.Subtree.Page(ctx, query, size, maxFirst, after)
	if err != nil {
		return nil, err
	}
	result := &model.NodeConnection{Edges: []model.NodeEdge{}, PageInfo: &model.PageInfo{}}
	if page == nil {
		if query.WelcomeOnly {
			result.TotalCount = new(0)
			return result, nil
		}
		return nil, nil
	}
	result.PageInfo.HasNextPage, result.PageInfo.HasPreviousPage = page.HasNext, page.HasPrevious
	result.Edges = make([]model.NodeEdge, 0, len(page.Rows))
	parents := make(map[uuid.UUID]*model.Space)
	for _, row := range page.Rows {
		node, err := bootNodeWithParents(page.Headers[row.ID], page.Headers, parents)
		if err != nil {
			return nil, err
		}
		result.Edges = append(result.Edges, model.NodeEdge{Node: node, Cursor: row.Cursor})
	}
	if len(result.Edges) > 0 {
		result.PageInfo.StartCursor = &result.Edges[0].Cursor
		result.PageInfo.EndCursor = &result.Edges[len(result.Edges)-1].Cursor
	}
	return result, nil
}

// connectionNodes is the selection on a connection field's edges.node, one part for each edges.node selected.
func connectionNodes(ctx context.Context) []ast.SelectionSet {
	return edgeNodes(graphql.GetOperationContext(ctx), graphql.GetFieldContext(ctx).Field.Selections)
}

func edgeNodes(operation *graphql.OperationContext, selections ast.SelectionSet) []ast.SelectionSet {
	return selectedChildren(operation, selectedChildren(operation, []ast.SelectionSet{selections}, "edges"), "node")
}

// spacesQuery is a spaces root list through the page statement's ordered listing: a space's children in its
// sort_mode (an empty connection under a face-only, hidden or unknown parent) or, with a nil parent, the top level by
// status, promoted then oldest first or newest first. An account lists its roots and descendants. Preflight
// and the resolver bind the same cursor scope.
func spacesQuery(operation *graphql.OperationContext, parent uuid.UUID, account, accountOf *uuid.UUID, statuses []string, membership, includeChildren, newest bool, mostActiveDays *int, public *bool, edges ast.SelectionSet) app.SubtreeQuery {
	list := app.SpaceList{FilterKeys: []string{"parent"}}
	switch {
	case account != nil || accountOf != nil: // H-space-d1: all depths, with the account’s candidates under their own READ
		list = app.SpaceList{FilterKeys: []string{"account"}, Account: account, AccountOf: accountOf}
	case membership: // the viewer's member spaces at any depth, by creation
		list = app.SpaceList{FilterKeys: []string{"membership"}, Membership: true, IncludeChildren: includeChildren}
	case parent == uuid.Nil:
		list = app.SpaceList{FilterKeys: []string{"depths", "status"}, MostActiveDays: mostActiveDays, Newest: newest && mostActiveDays == nil}
		if mostActiveDays != nil { // levels 0 and 1 ranked by their own activity
			list.FilterKeys = append(list.FilterKeys, "mostActiveDays")
		}
		if len(statuses) == 0 {
			statuses = []string{"active"}
		}
		for _, status := range statuses {
			list.Statuses = append(list.Statuses, strings.ToLower(status))
		}
	}
	if public != nil {
		list.Public = public
		list.FilterKeys = append(list.FilterKeys, "public")
	}
	selection := spaceSelection(operation, edgeNodes(operation, edges)...)
	for _, field := range graphql.CollectFields(operation, edges, nil) {
		selection.Total = selection.Total || field.Name == "totalCount"
	}
	return app.SubtreeQuery{Root: parent, RequireRoot: parent != uuid.Nil, List: &list, Selection: selection}
}

func (r *queryResolver) spacesList(ctx context.Context, query app.SubtreeQuery, first *int, after *string) (*model.SpaceConnection, error) {
	size := app.SpacesListLimit
	if first != nil {
		size = *first
	}
	page, err := r.Svc.Subtree.Page(ctx, query, size, app.SpacesListLimit, after)
	if err != nil {
		return nil, err
	}
	result := &model.SpaceConnection{Edges: []model.SpaceEdge{}, PageInfo: &model.PageInfo{HasPreviousPage: after != nil}}
	if page == nil {
		return result, nil
	}
	parents := map[uuid.UUID]*model.Space{}
	for _, row := range page.Rows {
		result.Edges = append(result.Edges, model.SpaceEdge{Node: bootSpaceWith(page.Headers[row.ID], page.Headers, parents), Cursor: row.Cursor})
	}
	result.PageInfo.HasNextPage, result.TotalCount = page.HasNext, page.Total
	if len(result.Edges) > 0 {
		result.PageInfo.StartCursor, result.PageInfo.EndCursor = &result.Edges[0].Cursor, &result.Edges[len(result.Edges)-1].Cursor
	}
	return result, nil
}

// spaceSelection names the Space, Template, Post and About fields, SpaceCan flags, parents and lead, host and provider
// Actor fields a read selects.
// nestedNodeReads are a row's references read by their own verdict, with the types their selections may name: a template's
// body (its space or post) and scope (the minimal pack face), a response's parent post.
var nestedNodeReads = map[string][]string{
	"body":  {"Space", "Post", "Document", "Node"},
	"space": {"Space", "Node"},
	"scope": {"InnovationPack", "Node"}, "parentPost": {"Post", "Node"},
	"stages": {"Stage"}, "currentStage": {"Stage"}, "stage": {"Stage"}, "defaultTemplate": {"Template", "Node"},
}

// selectsType reports whether a selection set names typeName in an inline fragment or a fragment spread.
func selectsType(selections ast.SelectionSet, typeName string) bool {
	for _, selection := range selections {
		switch s := selection.(type) {
		case *ast.InlineFragment:
			if s.TypeCondition == typeName || selectsType(s.SelectionSet, typeName) {
				return true
			}
		case *ast.FragmentSpread:
			if s.Definition != nil && (s.Definition.TypeCondition == typeName || selectsType(s.Definition.SelectionSet, typeName)) {
				return true
			}
		}
	}
	return false
}

func selectsOnly(operation *graphql.OperationContext, selections ast.SelectionSet, target, name string) bool {
	return singleSelectedField(operation, selections, []string{target}) == name
}

func singleSelectedField(operation *graphql.OperationContext, selections ast.SelectionSet, types []string) string {
	name := ""
	for _, field := range graphql.CollectFields(operation, selections, types) {
		if field.Name == "__typename" {
			continue
		}
		if name != "" && name != field.Name {
			return ""
		}
		name = field.Name
	}
	return name
}

func referencePaths(operation *graphql.OperationContext, paths []string, field graphql.CollectedField) []string {
	if child := singleSelectedField(operation, field.Selections, nil); child != "" {
		return appendSelectionField(paths, field.Name+"."+child)
	}
	return paths
}

// pageRowTypes are the types a node or subtree row may be.
var pageRowTypes = []string{"Space", "Node", "Template", "Post", "Document", "Room", "GenericNode", "InnovationPack", "InnovationHub", "Forum", "ForumCategory"}

func spaceSelection(operation *graphql.OperationContext, parts ...ast.SelectionSet) app.SpaceSelection {
	return spaceSelectionOf(operation, func(satisfies []string) []graphql.CollectedField {
		return collectParts(operation, parts, satisfies)
	})
}

// spaceSelectionOf is spaceSelection over the fields collect returns for a type list: gqlgen's own sets collected through
// the request's cache, or fields already collected from them (a post header's fields).
func spaceSelectionOf(operation *graphql.OperationContext, collect func(satisfies []string) []graphql.CollectedField) app.SpaceSelection {
	selection := app.SpaceSelection{Fields: []string{}, Can: []string{}}
	collector := spaceSelectionCollector{operation: operation, selection: &selection}
	// a node or subtree row may be a template, a post (the create dialogs' preview) or a document, each answered at its own tier
	collector.collectFields(&selection.Fields, &selection.Facets, collect(pageRowTypes))
	if slices.Contains(selection.Fields, "privileges") { // GenericNode selects its own set in the shared page evaluator.
		selection.Can = appendSelectionField(selection.Can, app.PagePrivilegeSet)
	}
	selection.SummaryFields = summarySelection(collect([]string{"Room", "Node"}))
	postFields := collectPostReadFields(operation, collect(nil))
	for _, field := range postFields.ContributorFields() {
		selection.Fields = appendSelectionField(selection.Fields, field)
	}
	selection.PostFields.DocumentCan = postFields.DocumentCan
	needsBoard := postFields.NeedsBoard()
	if needsBoard || postFields.Content {
		selection.Fields = appendSelectionField(selection.Fields, "contentKind")
	}
	if needsBoard || postFields.Reactions || postFields.Content {
		// The room is an unranked reference, even when read beside other Post values.
		postFields.Rooms = false
		for _, fields := range []*[]string{&postFields.Selected, &postFields.TaskSelected, &postFields.ParentSelected} {
			*fields = slices.DeleteFunc(*fields, func(field string) bool { return field == "room" })
		}
		selection.PostFields = postFields
	}
	// A CLASSIFICATION template's body is its choice set, folded like a space's, and only
	// when the body selection names Classification, so other body reads keep their plan and cost.
	if slices.Contains(selection.Fields, "classifications") || collector.classificationBody {
		namespace := "core"
		selection.ProjectedFacets = append(selection.ProjectedFacets, app.FacetFilter{Namespace: &namespace, Names: []string{"classification"}})
	}
	if len(collector.documents) != 0 {
		documents := spaceSelection(operation, collector.documents...)
		selection.TemplateDocuments = &documents
	}
	if len(collector.room) != 0 {
		room := spaceSelection(operation, collector.room...)
		selection.CommentRoom = &room
	}
	return selection
}

func summarySelection(fields []graphql.CollectedField) map[string][]string {
	var roomFields []string
	for _, field := range fields {
		switch field.Name {
		case "kind":
			if field.ObjectDefinition != nil && field.ObjectDefinition.Name == "Room" {
				roomFields = append(roomFields, field.Name)
			}
		case "messageCount", "lastMessageAt":
			roomFields = append(roomFields, field.Name)
		}
	}
	if len(roomFields) == 0 {
		return nil
	}
	return map[string][]string{"room": roomFields}
}

type spaceSelectionCollector struct {
	operation  *graphql.OperationContext
	selection  *app.SpaceSelection
	documents  []ast.SelectionSet
	room       []ast.SelectionSet
	forumDepth int32  // the forum list being collected: Forum.categories 1, ForumCategory.posts one deeper
	forumRoot  string // the entity type declaring the outermost list being collected
	subspaces  int    // the Space.subspaces nesting being collected
	// classificationBody: a template body selection names Classification, so the core/classification facet is folded.
	classificationBody bool
}

// forumListRoots names the one type declaring each forum list: only a node of that type walks for it.
var forumListRoots = map[string]string{"categories": "forum", "posts": "forum_category"}

// forumList collects a forum document's own children, read by the node's walk below a root of the list's declaring type:
// a fragment that does not apply to the node walks nothing.
func (c *spaceSelectionCollector) forumList(fields *[]string, facets *app.FacetFilters, field graphql.CollectedField) {
	if c.forumDepth == 0 {
		c.forumRoot = forumListRoots[field.Name]
	}
	c.forumDepth++
	if c.selection.ChildDepths == nil {
		c.selection.ChildDepths = map[string]int32{}
	}
	c.selection.ChildDepths[c.forumRoot] = max(c.selection.ChildDepths[c.forumRoot], c.forumDepth)
	c.collect(fields, facets, []string{"ForumCategory", "Post", "Node"}, field.Selections)
	c.forumDepth--
}

// actorCarriers are the fields whose objects name actors: a post's reactors and a document's attestation issuers.
var actorCarriers = []string{"reactions", "attestations"}

func (c *spaceSelectionCollector) collect(fields *[]string, facets *app.FacetFilters, satisfies []string, parts ...ast.SelectionSet) {
	c.collectFields(fields, facets, collectParts(c.operation, parts, satisfies))
}

func (c *spaceSelectionCollector) collectFields(fields *[]string, facets *app.FacetFilters, collected []graphql.CollectedField) {
	operation, selection := c.operation, c.selection
	for _, field := range collected {
		switch field.Name {
		case "offers":
			*fields = appendSelectionField(*fields, "docType") // Load the document face for the separate offers read.
			continue
		case "room":
			c.room = append(c.room, field.Selections)
			continue
		case "curated":
			c.collectCurated(fields, facets, field)
			continue
		}
		*fields = appendSelectionField(*fields, field.Name)
		selection.ReferencePaths = referencePaths(operation, selection.ReferencePaths, field)
		if c.collectActorField(fields, facets, field) {
			continue
		}
		switch field.Name {
		case "about":
			*facets = append(*facets, aboutFacetFilters(operation, field.Selections)...)
			c.collect(fields, facets, []string{"About"}, field.Selections)
		case "links":
			*fields = linkFileSelection(operation, field.Selections, *fields)
		case "can":
			c.collectCan(fields, field)
		case "categories", "posts":
			c.forumList(fields, facets, field)
		case "parent", "subspaces":
			c.collectRelatedSpaces(fields, facets, field)
		case "membership":
			c.collectMembership(field)
		case "content": // a post's content: its document is read by its own verdict; the other arms are the post's own values
			c.collect(fields, facets, []string{"Document", "Node"}, contentArmSelection(operation, "DocumentContent", "document", field.Selections)...)
			c.collect(fields, facets, []string{"Post", "Node"}, contentArmSelection(operation, "TaskBoardContent", "tasks", field.Selections)...)
			c.collectContributorFaces(c.actorReferences(fields, facets, field)...)
			c.collect(fields, facets, []string{"Space", "Node"}, contentArmSelection(operation, "SpacesContent", "spaces", field.Selections)...)
		case "documents": // only Template declares this node field
			c.documents = append(c.documents, field.Selections)
		case "body", "scope", "parentPost", "space", "stages", "currentStage", "stage", "defaultTemplate":
			c.noteClassificationBody(field)
			c.collect(fields, facets, nestedNodeReads[field.Name], field.Selections)
		}
	}
}

// collectRelatedSpaces joins the fields of the spaces a space relates to the page's: its parent's, and its children's, each
// nesting of which is one more round of their faces.
func (c *spaceSelectionCollector) collectRelatedSpaces(fields *[]string, facets *app.FacetFilters, field graphql.CollectedField) {
	if field.Name == "parent" {
		c.selection.Parents = true
		c.collect(&c.selection.Fields, &c.selection.Facets, []string{"Space", "Node"}, field.Selections)
		return
	}
	c.subspaces++
	c.selection.SubspaceDepth = max(c.selection.SubspaceDepth, c.subspaces)
	c.collect(fields, facets, []string{"Space", "Node"}, field.Selections)
	c.subspaces--
}

func (c *spaceSelectionCollector) collectContributorFaces(parts ...ast.SelectionSet) {
	var fields []string
	c.collect(&fields, &c.selection.ActorFacets, actorTypes, parts...)
	for _, name := range fields {
		if !slices.Contains(platformFields, name) {
			c.selection.ActorFields = appendSelectionField(c.selection.ActorFields, name)
		}
	}
}

// noteClassificationBody marks a template body selection that names Classification, so the read folds core/classification.
func (c *spaceSelectionCollector) noteClassificationBody(field graphql.CollectedField) {
	if field.Name == "body" && selectsType(field.Selections, "Classification") {
		c.classificationBody = true
	}
}

// collectCan puts a row's can capabilities in the page's can list; an actor face's (a lead's, a host's) go to the
// face's own fields, which answer its can rules by name (subtree.sql type_rule, Actor context).

func (c *spaceSelectionCollector) collectActorField(fields *[]string, facets *app.FacetFilters, field graphql.CollectedField) bool {
	if (field.Definition == nil || field.Definition.Type.Name() != "Actor") && !slices.Contains(actorCarriers, field.Name) {
		return false
	}
	c.collect(&c.selection.ActorFields, &c.selection.ActorFacets, actorTypes, c.actorReferences(fields, facets, field)...)
	selectOwnerAccount(c.operation, field.Name, c.selection, field.Selections)
	return true
}

func (c *spaceSelectionCollector) collectCurated(fields *[]string, facets *app.FacetFilters, field graphql.CollectedField) {
	if field.ObjectDefinition != nil && field.ObjectDefinition.Name == "InnovationHub" {
		c.selection.HubCurated = true
	} else {
		*fields = appendSelectionField(*fields, field.Name)
	}
	c.selection.ReferencePaths = referencePaths(c.operation, c.selection.ReferencePaths, field)
	for _, item := range graphql.CollectFields(c.operation, field.Selections, []string{"CuratedItem"}) {
		if item.Name == "node" {
			c.collect(fields, facets, []string{"Node", "Space", "InnovationPack", "InnovationHub"}, item.Selections)
			c.collect(&c.selection.ActorFields, &c.selection.ActorFacets, actorTypes, item.Selections)
			selectOwnerAccount(c.operation, "curated", c.selection, item.Selections)
		}
	}
}

func (c *spaceSelectionCollector) collectCan(fields *[]string, field graphql.CollectedField) {
	actor := field.Definition.Type.Name() == "ActorCan"
	for _, capability := range graphql.CollectFields(c.operation, field.Selections, nil) {
		name := capability.Name
		switch {
		case actor && name != "__typename":
			*fields = appendSelectionField(*fields, name)
		case actor:
		case name == "privileges" && field.Definition.Type.Name() == "ForumCan":
			c.selection.Can = appendSelectionField(c.selection.Can, app.ForumPrivilegeSet)
		case name == "privileges" && field.Definition.Type.Name() == "PostCan":
			c.selection.Can = appendSelectionField(c.selection.Can, app.PostPrivilegeSet)
		case name == "privileges" && field.Definition.Type.Name() == "SpaceCan":
			c.selection.Can = appendSelectionField(c.selection.Can, app.PagePrivilegeSet)
		default:
			c.selection.Can = appendSelectionField(c.selection.Can, name)
			c.noteStanding((name == "join" || name == "apply") && field.Definition.Type.Name() == "SpaceCan")
		}
	}
}

// collectMembership notes a Space's membership selection that asks the viewer's standing; an actor face's is its own selection's.
func (c *spaceSelectionCollector) collectMembership(field graphql.CollectedField) {
	space := field.ObjectDefinition != nil && field.ObjectDefinition.Name == "Space"
	if asked := space && selectsStandingField(c.operation, field.Selections); asked {
		c.noteStanding(true)
		c.selection.Fields = appendSelectionField(c.selection.Fields, "membership.status") // the field's own read verdict
	}
}

// noteStanding records that a space face of the document selects the viewer's standing (a status, request or joining preview, or
// a join or apply flag), wherever the selection reaches it. The document then reads the standing of every space face it
// resolves, once, by their ids: nothing counts levels or steps from a face, and the page's rows carry no column for it.
func (c *spaceSelectionCollector) noteStanding(asked bool) {
	if asked {
		c.selection.MembershipStatus = true
	}
}

func linkFileSelection(operation *graphql.OperationContext, selections ast.SelectionSet, fields []string) []string {
	if selectsField(operation, "file", selections) {
		return appendSelectionField(fields, "links.file")
	}
	return fields
}

func (c *spaceSelectionCollector) actorReferences(fields *[]string, facets *app.FacetFilters, field graphql.CollectedField) []ast.SelectionSet {
	operation, selection := c.operation, c.selection
	switch field.Name {
	case "host":
		selection.Host = true
	case "leads":
		selection.Leads = true
	case "content":
		var contributors contributorSelection
		contributors.collect(operation, field.Selections)
		// a poll's voters are actor faces too, read with the fields selected under them
		actors := slices.Concat(contributors.actors, contentArmSelection(operation, "PollOption", "voters",
			contentArmSelection(operation, "PollContent", "options", field.Selections)...))
		if len(actors) > 0 {
			selection.ActorFields = appendSelectionField(selection.ActorFields, "displayName")
			selectAccount(operation, actors, selection)
		}
		return actors
	}
	actors := []ast.SelectionSet{field.Selections}
	if field.Name == "attestations" {
		// the subject is this document: fields selected only under it join the document's own read
		c.collect(fields, facets, []string{"Document", "Node"}, contentArmSelection(operation, "Attestation", "subject", field.Selections)...)
		actors = contentArmSelection(operation, "Attestation", "issuer", field.Selections)
		selection.Issuers = selection.Issuers || len(actors) > 0
		selection.Payloads = selection.Payloads || len(contentArmSelection(operation, "Attestation", "payloadFile", field.Selections)) > 0
	}
	if field.Name == "reactions" {
		actors = nil
		for _, summary := range graphql.CollectFields(operation, field.Selections, []string{"ReactionSummary"}) {
			if summary.Name == "reactors" {
				actors = append(actors, contentArmSelection(operation, "Reactor", "actor", summary.Selections)...)
			}
		}
	}
	if len(actors) > 0 {
		// Actor mappers build the face's About on its name.
		selection.ActorFields = appendSelectionField(selection.ActorFields, "displayName")
	}
	return actors
}

type contributorSelection struct {
	actors     []ast.SelectionSet
	types      []string
	unfiltered bool
}

func (s *contributorSelection) collect(op *graphql.OperationContext, selections ast.SelectionSet) {
	for _, field := range graphql.CollectFields(op, selections, []string{"ContributorsContent"}) {
		switch field.Name {
		case "contributors":
			s.unfiltered = true
			s.actors = append(s.actors, field.Selections)
		case "contributorDetails":
			s.actors = append(s.actors, contentArmSelection(op, "ContributorDetail", "actor", field.Selections)...)
			if kind, ok := field.ArgumentMap(op.Variables)["actorType"].(string); ok {
				if !slices.Contains(s.types, kind) {
					s.types = append(s.types, kind)
				}
			} else {
				s.unfiltered = true
			}
		}
	}
}

func (s contributorSelection) typeFilter() []string {
	if s.unfiltered {
		return nil
	}
	return s.types
}

// appendSelectionField adds a selected field the page reads; ForumCategory.archived is no read field (no stored state,
// answered by the category's READ).
func appendSelectionField(fields []string, name string) []string {
	if strings.HasPrefix(name, "__") || name == "archived" || slices.Contains(fields, name) {
		return fields
	}
	return append(fields, name)
}

// contentArmSelection lists the selections of fieldName under the contentType arm, one part for each place it is selected.
func contentArmSelection(operation *graphql.OperationContext, contentType, fieldName string, parts ...ast.SelectionSet) []ast.SelectionSet {
	var selected []ast.SelectionSet
	for _, field := range collectParts(operation, parts, []string{contentType}) {
		if field.Name == fieldName {
			selected = append(selected, field.Selections)
		}
	}
	return selected
}

// nodeSelection is a node(id) read's selection: a space's, and an actor face's fields should the node be an actor.
func nodeSelection(operation *graphql.OperationContext, parts ...ast.SelectionSet) app.SpaceSelection {
	selection := spaceSelection(operation, parts...)
	selection.Parents = selection.Parents || slices.Contains(selection.Fields, "space")
	for _, field := range collectParts(operation, parts, []string{"Document", "Post"}) {
		if field.Name == "url" {
			selection.Parents = true
			break
		}
	}
	selectActorFace(operation, parts, &selection)
	selectPageMembership(operation, parts, &selection)
	return selection
}

func selectActorFace(operation *graphql.OperationContext, parts []ast.SelectionSet, selection *app.SpaceSelection) {
	fields, filters := actorFieldsAndFacets(operation, parts)
	if knowledge := contentArmSelection(operation, "Agent", "knowledge", parts...); len(knowledge) > 0 {
		collector := spaceSelectionCollector{operation: operation, selection: selection}
		collector.collect(&selection.Fields, &selection.Facets, []string{"Space", "Node"}, knowledge...)
	}
	// the relation fields are read by their own statement, never by the face
	fields = slices.DeleteFunc(fields, func(field string) bool { return slices.Contains(platformFields, field) })
	selection.ActorFields = append(append([]string{}, selection.ActorFields...), fields...)
	selection.ActorFacets = append(selection.ActorFacets, filters...)
	if relations := platformSelection(operation, parts...); relations != nil {
		selection.PlatformFields = relations
	}
	selectAccount(operation, parts, selection)
}

// selectAccount adds Actor.account's selection on a face to the root's account schedule: beyond its id, the
// account read with its hosted and plan assignments when selected; its id alone is the page's declared reference.
func selectAccount(operation *graphql.OperationContext, parts []ast.SelectionSet, selection *app.SpaceSelection) {
	for _, field := range collectParts(operation, parts, nil) {
		switch {
		case field.Name != "account":
		case selectsOnly(operation, field.Selections, "AccountSummary", "id"):
			selection.AccountID = true
		default:
			addAccountFields(operation, field.Selections, selection)
		}
	}
}

// selectOwnerAccount is the Actor.account an actor field (Space.host, leads, Post.author, a request's createdBy) selects of
// the faces only the page names, kept under that field and read after the page: beyond its id
// (Account), or its id alone where the page's declared reference does not answer it; the account's host is the owner's own
// face, so its fields join the actor faces.
func selectOwnerAccount(operation *graphql.OperationContext, field string, selection *app.SpaceSelection, parts ...ast.SelectionSet) {
	var owner app.SpaceSelection
	if !selectsField(operation, "account", parts...) {
		return
	}
	selectAccount(operation, parts, &owner)
	selection.HostedDepth = max(selection.HostedDepth, owner.HostedDepth)
	if selection.OwnerAccounts = app.AddOwnerAccount(selection.OwnerAccounts, field, &owner); owner.Account {
		for _, name := range owner.ActorFields {
			selection.ActorFields = appendSelectionField(selection.ActorFields, name)
		}
		selection.ActorFacets = append(selection.ActorFacets, owner.ActorFacets...)
	}
	if owner.Hosted != nil { // the page faces what a late hosted selects, so a hosted row already on it answers it too
		selection.MergeFaces(*owner.Hosted)
	}
}

// addAccountFields adds one AccountSummary selection (its merged children) to the root's account schedule: the account
// read, its plan assignments and hosted when selected, and AccountSummary.host's face fields, the account's actor being
// the face itself.
func addAccountFields(operation *graphql.OperationContext, account ast.SelectionSet, selection *app.SpaceSelection) {
	for _, field := range graphql.CollectFields(operation, account, []string{"AccountSummary"}) {
		switch field.Name {
		case "id", "host", "__typename", "hosted":
		default:
			selection.AccountDetails = true
		}
	}
	selection.Account = true
	selection.AccountPlans = selection.AccountPlans || selectsField(operation, "planAssignments", account)
	if selection.AccountHost = selection.AccountHost || selectsField(operation, "host", account); selection.AccountHost {
		selection.HostedDepth = max(selection.HostedDepth, 1) // a host that is not the owner, an agent's, is a late row of its own
	}
	if rows := selectedChildren(operation, []ast.SelectionSet{account}, "hosted"); len(rows) > 0 {
		hosted := hostedSelection(operation, rows...)
		selection.Hosted, selection.HostedDepth = app.MergeOptional(selection.Hosted, hosted), max(selection.HostedDepth, 1+hosted.HostedDepth)
	}
	hostFields, hostFacets := actorFieldsAndFacets(operation, selectedChildren(operation, []ast.SelectionSet{account}, "host"))
	if hostFields = slices.DeleteFunc(hostFields, func(name string) bool { return slices.Contains(platformFields, name) }); len(hostFields) > 0 {
		selection.ActorFields = append(append([]string{}, selection.ActorFields...), hostFields...)
		selection.ActorFacets = append(selection.ActorFacets, hostFacets...)
	}
}

// selectPageMembership adds what the faces that ask for the viewer's standing read of it: the request summary a membership
// selects with the actor faces of its creator, and the flags of the actor faces (an organization's join and apply need its
// standing). Which faces ask is the collector's record.
func selectPageMembership(operation *graphql.OperationContext, parts []ast.SelectionSet, selection *app.SpaceSelection) {
	member := selectedChildren(operation, parts, "membership")
	request := selectedChildren(operation, member, "request")
	fields, creator := requestSummarySelection(operation, request)
	if selectsFlag(selection.ActorFields) && !slices.Contains(selection.ActorFields, "membership") {
		selection.ActorFields = append(selection.ActorFields, "membership")
	}
	// A joining preview or wider request takes the standing the page reads, as a status or the flags do, so a face's standing
	// has one source whichever of them are selected; the request's view is then loaded for its own id.
	if len(request) != 0 && fields != nil && !selectsField(operation, "wouldJoin", member...) {
		selection.MembershipRequestFields = fields
		actorFields, facets := actorFieldsAndFacets(operation, creator)
		selection.ActorFields = append(selection.ActorFields, actorFields...)
		selection.ActorFacets = append(selection.ActorFacets, facets...)
		selectOwnerAccount(operation, "createdBy", selection, creator...)
	}
}

// selectsFlag is whether the join or apply flag is among the selected can fields.
func selectsFlag(fields []string) bool {
	return slices.Contains(fields, "join") || slices.Contains(fields, "apply")
}

// standingFields are the Membership fields the viewer's standing on a face answers: its carrier holds them all.
var standingFields = []string{"status", "request", "wouldJoin"}

// standingSelection says whether a membership selection asks any standing field, and whether it asks nothing else. A
// reference face (a parent) serves only a selection of the second kind, the page-only rest of its membership staying null.
func standingSelection(operation *graphql.OperationContext, selections ast.SelectionSet) (asked, only bool) {
	only = true
	for _, field := range graphql.CollectFields(operation, selections, []string{"Membership"}) {
		switch {
		case field.Name == "__typename":
		case slices.Contains(standingFields, field.Name):
			asked = true
		default:
			only = false
		}
	}
	return asked, asked && only
}

func selectsStandingField(operation *graphql.OperationContext, selections ast.SelectionSet) bool {
	asked, _ := standingSelection(operation, selections)
	return asked
}

func requestSummarySelection(operation *graphql.OperationContext, parts []ast.SelectionSet) ([]string, []ast.SelectionSet) {
	fields := []string{}
	var creator []ast.SelectionSet
	for _, field := range collectParts(operation, parts, []string{"MembershipRequest"}) {
		switch field.Name {
		case "createdBy":
			creator = append(creator, field.Selections)
			fallthrough
		case "id", "state", "direction", "message", "createdAt", "roles":
			fields = append(fields, field.Name)
		case "__typename":
		default:
			return nil, nil
		}
	}
	return fields, creator
}

// concreteActors and parkedActors mirror bootActor and bootParkedActor (entity type, parked origin); others are GenericActor.
var concreteActors = map[string]string{"user": "User", "organization": "Organization", "virtual_contributor": "Agent"}
var parkedActors = map[string]string{"user": "User", "guest": "User", "organization": "Organization"}

func concreteActor(entityType, parkedFrom string) string {
	return cmp.Or(concreteActors[entityType], parkedActors[parkedFrom], "GenericActor")
}

// actorTypes are the Actor implementations: the node's type is known only after the read, so it asks for all of them.
var actorTypes = []string{"Node", "Actor", "User", "Organization", "Agent", "GenericActor"}

// actorFields names an actor face's selected fields of the given types in spaceSelection's grammar: Actor and About names,
// the About's displayName (the actor mapper builds an About on it).
func actorFields(operation *graphql.OperationContext, parts []ast.SelectionSet, types ...string) []string {
	fields, _ := actorFieldsAndFacets(operation, parts, types...)
	return fields
}

func actorFieldsAndFacets(operation *graphql.OperationContext, parts []ast.SelectionSet, types ...string) ([]string, app.FacetFilters) {
	if types == nil {
		types = actorTypes
	}
	fields := []string{}
	var filters app.FacetFilters
	add := func(name string) { fields = appendSelectionField(fields, name) }
	var collect func(prefix string, parts []ast.SelectionSet, satisfies ...string)
	collect = func(prefix string, parts []ast.SelectionSet, satisfies ...string) {
		for _, field := range collectParts(operation, parts, satisfies) {
			// CollectFields keeps every field selected without a type condition; one declared on another type (a Space's own
			// fields, its can included, under a Space or Node selection) belongs to that type's face, not the actor's
			if field.ObjectDefinition != nil && !slices.Contains(satisfies, field.ObjectDefinition.Name) {
				continue
			}
			if field.Name == "can" {
				for _, capability := range graphql.CollectFields(operation, field.Selections, []string{"ActorCan"}) {
					if capability.Name != "__typename" {
						add(capability.Name) // an actor face answers its own can rules by name (subtree.sql type_rule, Actor context)
					}
				}
				continue
			}
			add(prefix + field.Name)
			switch field.Name {
			case "about":
				add("displayName")
				filters = append(filters, aboutFacetFilters(operation, field.Selections)...)
				collect("", []ast.SelectionSet{field.Selections}, "About")
			case "links":
				fields = linkFileSelection(operation, field.Selections, fields)
			case "membership":
				add("membership.status")
			}
		}
	}
	collect("", parts, types...)
	return fields, filters
}

func aboutFacetFilters(operation *graphql.OperationContext, selections ast.SelectionSet) app.FacetFilters {
	var filters app.FacetFilters
	for _, field := range graphql.CollectFields(operation, selections, []string{"About"}) {
		if field.Name != "facets" {
			continue
		}
		args := field.ArgumentMap(operation.Variables)
		filter := app.FacetFilter{}
		if namespace, ok := args["namespace"].(string); ok {
			filter.Namespace = &namespace
		}
		// Inline lists and coerced variables use []any. A scalar is also a valid singleton list.
		switch names := args["names"].(type) {
		case []any:
			filter.Names = make([]string, 0, len(names))
			for _, name := range names {
				if value, ok := name.(string); ok {
					filter.Names = append(filter.Names, value)
				}
			}
		case []string:
			filter.Names = names
		case string:
			filter.Names = []string{names}
		}
		filters = append(filters, filter)
	}
	return filters
}

// checkFace applies the face boundary to the fields of the face's concrete type plus extra (read on the face's behalf).
func checkFace(operation *graphql.OperationContext, parts []ast.SelectionSet, n *app.NodeHeader, extra ...string) error {
	return app.CheckActorFace(n, append(actorFields(operation, parts, "Node", "Actor", concreteActor(n.Type, n.Details.ParkedFrom)), extra...))
}

// boundedNode maps a node(id) read and applies the actor face boundary to it.
func boundedNode(operation *graphql.OperationContext, n *app.NodeHeader, headers app.BootDocument, parts ...ast.SelectionSet) (model.Node, error) {
	if n == nil {
		return nil, nil
	}
	if err := checkFace(operation, parts, n); err != nil {
		return nil, err
	}
	return bootNode(n, headers)
}
