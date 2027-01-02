package app

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

// PostFaceRow is one row the Post statement faces: an id another read admitted and the face fields its tier allows.
type PostFaceRow struct {
	ID                  uuid.UUID    `json:"id"`
	Allowed             []string     `json:"fields,omitempty"`
	Meta                *Meta        `json:"-"`
	PollBallots         *PollBallots `json:"-"`
	ContentKind         string       `json:"-"`
	ContentDocument     bool         `json:"content_owner,omitempty"`
	ContributorRefsOnly bool         `json:"-"`
	ContributorTypes    []string     `json:"contributor_types,omitempty"`
}

// PostFaceValues are one row's face values, each already masked by the row's allowed fields.
type PostFaceValues struct {
	Post      *NodeDetails
	Content   any
	Reactions *PostReactions
	ReadUsers *bool
}

// PollBallots are the raw votes the page already loaded, including an empty poll.
type PollBallots struct {
	Votes     []PollBallot
	ReadUsers *bool
}

type PollBallot struct {
	Option uuid.UUID
	Actor  *uuid.UUID
	Mine   bool
}

// PostFaceRepository is the Post statement: post and document faces apart from the shared
// page statement, read only when a face field is selected, in the page read's own read scope.
type PostFaceRepository interface {
	ReadScope
	PostFaces(ctx context.Context, rows []PostFaceRow, fields []string, readUsers *bool) (map[uuid.UUID]PostFaceValues, error)
	DocumentFaces(ctx context.Context, rows []PostFaceRow, read DocumentFaceRead) (map[uuid.UUID]*DocumentFace, error)
	ViewerOpenRequests(ctx context.Context, viewer uuid.UUID) (*ViewerOpenRequests, error)
}

// DocumentFaceRead reads the requested can flags and attestation payload files.
type DocumentFaceRead struct {
	CanFields []string
	Payloads  bool
}

// postFaceFields and documentFaceFields are the selected fields the Post statement answers (posts.graphql Post, Document).
var (
	postFaceFields = []string{"allowedResponseTypes", "responseKind", "responsePolicy", "responseDefaults", "commentsEnabled", "links", "parentPost",
		"status", "publishedAt", "updatedAt", "availableEvents", "responseCount", "content", "framing", "framingKind", "reactions", "contributors", "counts", "selectedIds"}
	documentFaceFields = []string{"docType", "role", "about", "preview", "contentFile", "engine", "updatePolicy",
		"updatedAt", "contentVersion", "draftExpiresAt", "versions", "can", "attestations", "createdBy", "previewSettings"} // about: a document serves it only when standalone, a face value
)

// FieldsWithFaceDependencies adds the engine needed by saveServiceAvailable. The original selection still binds the cursor.
func (s SpaceSelection) FieldsWithFaceDependencies() []string {
	return includeDocumentEngine(s.Fields)
}

func includeDocumentEngine(fields []string) []string {
	if slices.Contains(fields, "saveServiceAvailable") && !slices.Contains(fields, "engine") {
		return append(slices.Clone(fields), "engine")
	}
	return fields
}

// LoadFaces fills the requested Post and Document faces for the admitted rows and their selected references.
func (s *SubtreeService) LoadFaces(ctx context.Context, headers BootDocument, selection SpaceSelection) error {
	return s.completeFaces(ctx, headers, selection, nil)
}

func (s *SubtreeService) completeFaces(ctx context.Context, headers BootDocument, selection SpaceSelection, hub *hubPageDetails) error {
	if err := s.loadFaces(ctx, headers, selection, hub); err != nil {
		return err
	}
	if slices.Contains(selection.Fields, "planAssignments") {
		var spaces []uuid.UUID
		for id, header := range headers {
			if header.Type == "space" && header.CanReadField("planAssignments") {
				spaces = append(spaces, id)
			}
		}
		if len(spaces) != 0 {
			if s.Accounts == nil {
				return domain.ErrUnavailable
			}
			plans, err := s.Accounts.BatchSpacePlanAssignments(ctx, spaces)
			if err != nil {
				return err
			}
			for id, assignments := range plans {
				headers[id].SpacePlanAssignments = assignments
			}
		}
	}
	if s.Posts != nil {
		if err := s.Posts.decodeCardColumns(headers); err != nil {
			return err
		}
	}
	return s.readChildFaces(ctx, headers, selection)
}

// readChildFaces serves Space.subspaces as the next loader round once the document is complete, so its spaces include the
// ones its posts reference: the children they list that it does not hold are faced into it like late rows, by id with
// their own verdicts, each completed one nesting shallower; the last nesting lists no more.
func (s *SubtreeService) readChildFaces(ctx context.Context, headers BootDocument, selection SpaceSelection) error {
	if selection.SubspaceDepth == 0 {
		return nil
	}
	children := SubtreeQuery{Selection: selection}
	children.Selection.SubspaceDepth--
	if children.Selection.SubspaceDepth == 0 {
		children.Selection.Fields = slices.DeleteFunc(slices.Clone(selection.Fields), func(field string) bool { return field == "subspaces" })
	}
	for _, header := range headers {
		children.IDs = append(children.IDs, slices.DeleteFunc(slices.Clone(header.ChildIDs), func(id uuid.UUID) bool { return headers[id] != nil })...)
	}
	return faceInto(ctx, headers, children, s.lateFaces)
}

// loadPostFaces finishes a post page after its bound header reads supply the inputs.
func (s *SubtreeService) loadPostFaces(ctx context.Context, headers BootDocument, selection SpaceSelection) error {
	fields := selectedFaceFields(selection)
	posts, documents := faceRows(headers, fields, selection.PostFields, true, nil)
	if _, err := s.applyFaces(ctx, headers, selection, posts, documents, fields, nil); err != nil {
		return err
	}
	if selection.PostFields.HeaderSelection == nil {
		return nil
	}
	faces := *selection.PostFields.HeaderSelection
	faces.PostFields.Tasks, faces.PostFields.Columns = false, false
	faces.PostFields.Spaces = selection.PostFields.Spaces
	_, err := s.readPostFaceReferences(ctx, headers, faces, posts, nil)
	return err
}

func (s *SubtreeService) loadFaces(ctx context.Context, headers BootDocument, selection SpaceSelection, hub *hubPageDetails) error {
	stageRefs, err := s.loadStageDefaults(ctx, headers, selection)
	if err != nil {
		return err
	}
	if err := s.readFaceNodes(ctx, headers, selection, stageRefs, nil); err != nil {
		return err
	}
	templateRefs, err := s.loadTemplateFaces(ctx, headers, selection)
	if err != nil {
		return err
	}
	if err := s.loadHubDetails(ctx, headers, selection, hub); err != nil {
		return err
	}
	if err := s.readFaceNodes(ctx, headers, selection, templateRefs, catalogueHosts(headers, selection)); err != nil {
		return err
	}
	fields := selectedFaceFields(selection)
	if len(fields) == 0 {
		return nil
	}
	posts, documents := faceRows(headers, fields, selection.PostFields, false, nil)
	readUsers, err := s.applyFaces(ctx, headers, selection, posts, documents, fields, nil)
	if err != nil {
		return err
	}
	lookup := selection
	lookup.PostFields.Content = slices.Contains(selection.PostFields.ParentSelected, "content")
	lookup.PostFields.Reactions = slices.Contains(selection.PostFields.ParentSelected, "reactions")
	added := map[uuid.UUID]bool{}
	requested, err := s.readPostFaceReferences(ctx, headers, lookup, posts, added)
	if err != nil {
		return err
	}
	if len(added) == 0 {
		return nil
	}
	posts, documents = faceRows(headers, fields, selection.PostFields, true, added)
	if _, err := s.applyFaces(ctx, headers, selection, posts, documents, fields, readUsers); err != nil {
		return err
	}
	actors := unreadPostActors(headers, posts, requested)
	return s.readFaceQuery(ctx, headers, actorFaceQuery(selection, actors))
}

func (s *SubtreeService) readPostFaceReferences(ctx context.Context, headers BootDocument, selection SpaceSelection, posts []PostFaceRow, added map[uuid.UUID]bool) ([]uuid.UUID, error) {
	relations := selection.PostFields.ContributorRelations
	nodes, spaces, actors, contributors := faceReferences(headers, posts, relations != nil, selection.PostFields.Spaces)
	actors = documentActors(headers, actors, slices.Contains(selection.Fields, "createdBy") ||
		slices.Contains(selection.PostFields.DocumentFields, "createdBy"), selection.Issuers || selection.PostFields.Issuers)
	query := SubtreeQuery{IDs: nodes, Actors: actors, Selection: selection}
	var public map[uuid.UUID]*PublicActor
	if len(contributors) > 0 {
		if s.Accounts == nil {
			return nil, domain.ErrUnavailable
		}
		// A card's relation fields use the existing D0 batch for the authorized contributor set.
		query.Actors = contributors
		var err error
		public, _, err = relationQuery(ctx, s.Accounts, &query, relations)
		if err != nil {
			return nil, err
		}
		query.Actors = append(actors, query.Actors[len(contributors):]...)
	}
	if selection.PostFields.PollVoters && len(nodes) == 0 && len(contributors) == 0 {
		query = actorFaceQuery(selection, actors)
	}
	if err := s.readReferences(ctx, headers, query, spaces, added); err != nil {
		return nil, err
	}
	placeRelations(headers, public)
	return query.Actors, nil
}

// readReferences reads the rows a page's posts reference in one statement. The parent posts and actors join the page for
// the post-face step; the spaces complete as the page's own rows do (completeFaces), so a referenced space answers every
// selected field as it would on the page.
func (s *SubtreeService) readReferences(ctx context.Context, headers BootDocument, query SubtreeQuery, spaces []uuid.UUID, added map[uuid.UUID]bool) error {
	read, late := BootDocument{}, BootDocument{}
	if err := s.readFaceQuery(ctx, read, query); err != nil {
		return err
	}
	for _, id := range spaces {
		if header := read[id]; header != nil {
			late[id] = header
		}
	}
	if len(late) > 0 {
		if err := s.completeFaces(ctx, late, query.Selection, nil); err != nil {
			return err
		}
	}
	for _, document := range []BootDocument{read, late} {
		for id, header := range document {
			if added != nil && headers[id] == nil {
				added[id] = true
			}
			if headers[id] == nil || header.Details.IsActor && headers.Actor(id) == nil {
				headers.Place(id, header)
			}
		}
	}
	return nil
}

func actorFaceQuery(selection SpaceSelection, actors []uuid.UUID) SubtreeQuery {
	return SubtreeQuery{Keyed: true, Actors: actors,
		Selection: SpaceSelection{ActorFields: selection.ActorFields, ActorFacets: selection.ActorFacets}}
}

// readFaceNodes reads the referenced nodes and actor faces the document does not hold yet in one shared read by id.
func (s *SubtreeService) readFaceNodes(ctx context.Context, headers BootDocument, selection SpaceSelection, ids, actors []uuid.UUID) error {
	return s.readFaceQuery(ctx, headers, SubtreeQuery{IDs: ids, Actors: actors, Selection: selection})
}

func (s *SubtreeService) readFaceQuery(ctx context.Context, headers BootDocument, query SubtreeQuery) error {
	first := len(query.IDs) + len(query.Actors)
	if first == 0 {
		return nil
	}
	listing, err := s.Repository.ReadSubtreePage(ctx, query, nil, nil, first)
	if err != nil {
		return err
	}
	for id, header := range listing.Headers {
		if headers[id] == nil || header.Details.IsActor && headers.Actor(id) == nil {
			headers.Place(id, header)
		}
	}
	return nil
}

func (s *SubtreeService) applyFaces(ctx context.Context, headers BootDocument, selection SpaceSelection, posts, documents []PostFaceRow, fields []string, readUsers *bool) (*bool, error) {
	if len(posts)+len(documents) == 0 {
		return readUsers, nil
	}
	if s.Faces == nil {
		return nil, fmt.Errorf("post faces: %w", domain.ErrUnavailable)
	}
	if len(posts) > 0 {
		values, err := s.Faces.PostFaces(ctx, posts, fields, readUsers)
		if err != nil {
			return nil, err
		}
		for _, row := range posts {
			value := values[row.ID]
			readUsers = cmp.Or(readUsers, value.ReadUsers)
			header := headers[row.ID]
			applyFace(header, value)
			if slices.Contains(row.Allowed, "framing") && header.Details.FramingKind == "document" {
				documents = append(documents, PostFaceRow{ID: row.ID, Allowed: includeDocumentEngine(selection.PostFields.DocumentFields), ContentDocument: true})
			}
		}
	}
	if len(documents) == 0 {
		return readUsers, nil
	}
	values, err := s.Faces.DocumentFaces(ctx, documents, DocumentFaceRead{CanFields: selection.PostFields.DocumentCan,
		Payloads: selection.Payloads || selection.PostFields.Payloads})
	if err != nil {
		return nil, err
	}
	for id, face := range values {
		attachDocumentFace(headers, id, face)
	}
	return readUsers, nil
}

// documentActors adds selected actor references the page has yet to admit.
func documentActors(headers BootDocument, actors []uuid.UUID, creators, issuers bool) []uuid.UUID {
	if !creators && !issuers {
		return actors
	}
	add := func(id *uuid.UUID) {
		if id != nil && headers.Actor(*id) == nil && !slices.Contains(actors, *id) {
			actors = append(actors, *id)
		}
	}
	for _, header := range headers {
		if header.Document == nil {
			continue
		}
		if creators {
			add(header.Document.CreatedBy)
		}
		if issuers {
			for _, a := range header.Document.Attestations {
				add(a.Issuer)
			}
		}
	}
	return actors
}

// attachDocumentFace places a bound face and connects a content slot to its admitted parent.
func attachDocumentFace(headers BootDocument, id uuid.UUID, face *DocumentFace) {
	document := headers[id]
	if document == nil {
		document = &NodeHeader{ID: id, Type: "document", ParentID: face.Parent, Handle: face.Handle, Privileges: slices.Clone(face.Privileges)}
		headers[id] = document
	}
	if document.Has("READ") && !slices.Contains(face.Privileges, "READ") {
		face.Privileges = append(face.Privileges, "READ")
	}
	for i, attestation := range face.Attestations { // the caller's own pending attempts as signingEnd reads them
		face.Attestations[i] = attestation.asRead()
	}
	document.Document = face
	if document.ParentID == nil || face.StoredRole != "content" {
		return
	}
	parent := headers[*document.ParentID]
	if parent != nil && (parent.CanReadField("content") && postHasDocument(parent) ||
		parent.CanReadField("framing") && parent.Details.FramingKind == "document") {
		parent.Details.Content = PostContentDocument(document.ID)
	}
}

func postHasDocument(post *NodeHeader) bool {
	name := post.Details.ContentKind
	if post.Post != nil {
		name = &post.Post.ContentKind
	}
	return name != nil && kind.PostContentProjection(*name) == kind.ContentDocument
}

func selectedFaceFields(selection SpaceSelection) []string {
	fields := faceFields(selection.FieldsWithFaceDependencies())
	post := selection.PostFields
	if slices.Contains(post.Selected, "selectedIds") || slices.Contains(post.TaskSelected, "selectedIds") || slices.Contains(post.ParentSelected, "selectedIds") {
		fields = append(fields, "selectedIds")
	}
	if slices.Contains(fields, "reactions") {
		if selection.PostFields.Reactors {
			fields = append(fields, "reactors")
		}
		if selection.PostFields.ReactionFields == nil || slices.Contains(selection.PostFields.ReactionFields, "allowed") {
			fields = append(fields, "reactionAllowed")
		}
	}
	if selection.PostFields.PollVotes {
		fields = append(fields, "pollVotes")
	}
	if selection.PostFields.PollVoters {
		fields = append(fields, "pollVoters")
	}
	return fields
}

// faceFields are the selected fields the Post statement answers.
func faceFields(selected []string) []string {
	fields := []string{}
	for _, field := range selected {
		known := slices.Contains(postFaceFields, field) || slices.Contains(documentFaceFields, field)
		if known && !slices.Contains(fields, field) {
			fields = append(fields, field)
		}
	}
	return fields
}

// faceRows are the posts and documents the reader may READ, with the selected face fields their
// tiers allow; only the rows in only, when given.
func faceRows(headers BootDocument, fields []string, selection PostReadFields, distinguishParents bool, only map[uuid.UUID]bool) (posts, documents []PostFaceRow) {
	contentFields := includeDocumentEngine(selection.DocumentFields)
	for id, header := range headers {
		if !facedRow(header, fields, selection.Content) || only != nil && !only[id] {
			continue
		}
		row := PostFaceRow{ID: id, Allowed: []string{}, Meta: header.Details.Meta, PollBallots: header.Details.PollBallots, ContributorRefsOnly: selection.ContributorRefsOnly,
			ContributorTypes: selection.ContributorTypes}
		parent := distinguishParents && header.Post == nil
		row.selectFields(header, fields, selection, parent)
		if header.Type == "document" {
			documents = append(documents, row)
			continue
		}
		if parent && len(row.Allowed) == 0 {
			continue
		}
		row.ContentKind = faceContentKind(header)
		posts = append(posts, row)
		if slices.Contains(row.Allowed, "content") && postHasDocument(header) {
			documents = append(documents, PostFaceRow{ID: id, Allowed: contentFields, ContentDocument: true})
		}
	}
	return posts, documents
}

func (row *PostFaceRow) selectFields(header *NodeHeader, fields []string, selection PostReadFields, parent bool) {
	for _, field := range fields {
		tier := field
		if field == "selectedIds" {
			tier = "content"
		}
		if selection.selectsFaceField(header, field, parent) && header.CanReadField(tier) {
			row.Allowed = append(row.Allowed, field)
		}
	}
}

func faceContentKind(header *NodeHeader) string {
	if post := cmp.Or(header.Post, header.PostExtras); post != nil {
		return post.ContentKind
	}
	if header.Details.ContentKind != nil {
		return *header.Details.ContentKind
	}
	return ""
}

// facedRow is a READ post or document with one of its own face fields selected.
func facedRow(header *NodeHeader, fields []string, content bool) bool {
	if header == nil || !header.Has("READ") {
		return false
	}
	selects := func(own []string) bool {
		return slices.ContainsFunc(fields, func(f string) bool { return slices.Contains(own, f) })
	}
	return header.Type == "post" && selects(postFaceFields) || header.Type == "document" && (content || selects(documentFaceFields))
}

// faceReferences finds selected parent posts, actor faces and, when selected, a spaces post's spaces the page has yet
// to admit.
func faceReferences(headers BootDocument, rows []PostFaceRow, relations, selected bool) (nodes, spaces, actors, contributors []uuid.UUID) {
	add := func(list []uuid.UUID, id *uuid.UUID) []uuid.UUID {
		if id == nil || headers[*id] != nil || slices.Contains(list, *id) {
			return list
		}
		return append(list, *id)
	}
	seenActors := map[uuid.UUID]bool{}
	seenContributors := map[uuid.UUID]bool{}
	addActor := func(id uuid.UUID) {
		if headers.Actor(id) == nil && !seenActors[id] {
			seenActors[id] = true
			actors = append(actors, id)
		}
	}
	for _, row := range rows {
		d := headers[row.ID].Details
		nodes = add(nodes, d.ParentPostID)
		for _, id := range selectedSpaces(d.Content, selected) {
			spaces = add(spaces, &id)
		}
		for _, id := range namedActors(headers[row.ID]) {
			addActor(id)
		}
		if content, ok := d.Content.(PostContributorsContent); ok && !content.ReferencesOnly {
			for _, entry := range content.Entries {
				addActor(entry.ActorID)
				if relations && !seenContributors[entry.ActorID] {
					contributors = append(contributors, entry.ActorID)
					seenContributors[entry.ActorID] = true
				}
			}
		}
	}
	return append(nodes, spaces...), spaces, actors, contributors
}

// namedActors are the actors a post's face names beyond its references: its reactors and the voters its poll's results
// show the reader.
func namedActors(header *NodeHeader) (actors []uuid.UUID) {
	if post := cmp.Or(header.Post, header.PostExtras); post != nil {
		for _, reactor := range post.Reactions.Actors {
			actors = append(actors, reactor.Actor)
		}
	}
	if poll, ok := header.Details.Content.(PollDocument); ok && header.Details.PollBallots == nil {
		_, options := PollResults(poll)
		for _, option := range options {
			actors = append(actors, option.Voters...)
		}
	}
	return actors
}

// unreadPostActors batches the voters and reactors discovered after reading parent faces.
// Skip actors the previous read already checked, including those it refused.
func unreadPostActors(headers BootDocument, rows []PostFaceRow, requested []uuid.UUID) (actors []uuid.UUID) {
	if len(rows) == 0 {
		return nil
	}
	seen := make(map[uuid.UUID]bool, len(requested))
	for _, id := range requested {
		seen[id] = true
	}
	for _, row := range rows {
		for _, id := range namedActors(headers[row.ID]) {
			if !seen[id] && headers.Actor(id) == nil {
				seen[id] = true
				actors = append(actors, id)
			}
		}
	}
	return actors
}

// selectedSpaces is a spaces post's spaces when the page selects them.
func selectedSpaces(content any, selected bool) []uuid.UUID {
	if c, ok := content.(PostSpacesContent); ok && selected {
		return c.Spaces
	}
	return nil
}

// applyFace copies a row's masked face values onto its header.
func applyFace(header *NodeHeader, values PostFaceValues) {
	if values.Reactions != nil {
		post := header.Post
		if post == nil {
			post = header.PostExtras
			if post == nil {
				post = &PostDocument{ID: header.ID}
				header.PostExtras = post
			}
		}
		post.Reactions = *values.Reactions
	}
	if face := values.Post; face != nil {
		d := &header.Details
		d.ResponseKind, d.ResponsePolicy, d.ResponseDefaults, d.CommentsEnabled = face.ResponseKind, face.ResponsePolicy, face.ResponseDefaults, face.CommentsEnabled
		d.ParentPostID, d.PostStatus, d.PublishedAt = face.ParentPostID, face.PostStatus, face.PublishedAt
		d.UpdatedAt, d.AvailableEvents = face.UpdatedAt, face.AvailableEvents
		d.ResponseCount, d.ResponseCounts = face.ResponseCount, face.ResponseCounts
		d.AllowedResponseTypes = face.AllowedResponseTypes
		d.FramingKind = face.FramingKind
		if face.Links != nil {
			d.Links = face.Links
		}
	}
	if values.Content != nil {
		header.Details.Content = values.Content
	}
}
