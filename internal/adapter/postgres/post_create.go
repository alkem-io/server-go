package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/fileref"
	"github.com/alkem-io/server-go/internal/kind"
)

type postCreationRepository struct{ t *transaction }

func (t *transaction) PostCreation() app.PostCreationRepository {
	return &postCreationRepository{t: t}
}

func (r *postCreationRepository) Schemas() *kind.Schemas { return r.t.schemas }

func (r *postCreationRepository) ForumHandles(ctx context.Context, parent uuid.UUID, title string) (app.ForumHandles, error) {
	row, err := r.t.q.ForumPostHandles(ctx, sqlc.ForumPostHandlesParams{Title: title, Parent: parent})
	return app.ForumHandles{Taken: row.Taken, Candidates: row.Candidates, TitleTaken: row.TitleTaken}, mapErr(err)
}

func (r *postCreationRepository) State(ctx context.Context, parent uuid.UUID, childKind app.AuthorizationEntityKind) (*app.PostCreationParent, error) {
	return r.parentState(ctx, parent, childKind, true)
}

func (r *postCreationRepository) PlacementTarget(ctx context.Context, parent uuid.UUID, childKind app.AuthorizationEntityKind) (*app.PostCreationParent, error) {
	return r.parentState(ctx, parent, childKind, false)
}

func (r *postCreationRepository) parentState(ctx context.Context, parent uuid.UUID, childKind app.AuthorizationEntityKind, authorize bool) (*app.PostCreationParent, error) {
	row, err := r.t.q.PostCreationState(ctx, sqlc.PostCreationStateParams{Authorize: authorize,
		Parent: parent,
		Kind:   sqlc.AuthzEntityKind(childKind),
	})
	if err != nil {
		return nil, mapErr(err)
	}
	state := &app.PostCreationParent{
		Type: string(row.EntityType), Ancestors: row.Ancestors, AuthoringScope: row.AuthoringScopeID,
		RootSpace: row.RootSpace, Space: row.SpaceID, Readable: row.Readable, Writable: row.Writable,
		Kind: string(row.ContentKind.AuthzEntityKind), KindOptions: row.KindOptions,
		AllowedResponseTypes: row.AllowedResponseTypes, BoardFraming: row.BoardFraming, FormOptions: row.FormOptions,
		Status: row.ParentStatus, Audience: row.Audience,
		ResponsePolicy: row.ResponsePolicy, ResponseDefaults: row.ResponseDefaults,
	}
	if row.Privilege != "" {
		state.VerifiedOperation = app.VerifiedOperation{Operation: row.Privilege, Resource: parent}
	}
	return state, nil
}

func (r *postCreationRepository) CountActorResponses(ctx context.Context, parent, actor uuid.UUID, submission bool) (int64, error) {
	count, err := r.t.q.PostCreationResponseCount(ctx, sqlc.PostCreationResponseCountParams{Parent: parent, Actor: actor, Submission: submission})
	return count, mapErr(err)
}

func (r *postCreationRepository) Kind(ctx context.Context, postKind app.AuthorizationEntityKind) (app.PostCreationKind, error) {
	row, err := r.t.q.PostCreationKind(ctx, sqlc.AuthzEntityKind(postKind))
	return app.PostCreationKind{Role: row.Role, HasRoom: row.HasRoom, Options: row.Options}, mapErr(err)
}

func (r *postCreationRepository) EvaluateAuthorization(ctx context.Context, demands []app.AuthorizationDemand, proofs bool) ([]app.AuthorizationDecision, error) {
	return r.t.EvaluateAuthorization(ctx, demands, proofs)
}

func (r *postCreationRepository) Plan(ctx context.Context, parent uuid.UUID, mode app.CopyMode, gate app.VerifiedOperation, blueprint json.RawMessage) (app.CopyPlan, error) {
	plan, err := r.t.q.PlanCopy(ctx, sqlc.PlanCopyParams{Parent: parent, Mode: mode,
		Operation: sqlc.AuthzPrivilege(gate.Operation), OperationResource: gate.Resource, Blueprint: fileref.BlueprintForStorage(blueprint, r.t.fileOrigin)})
	var state interface{ SQLState() string }
	if errors.As(err, &state) && state.SQLState() == "AKB02" {
		return plan, app.ErrInvalidDraftAdoption
	}
	return plan, mapErr(err)
}

func (r *postCreationRepository) FirstOrder(ctx context.Context, parent uuid.UUID, stage *uuid.UUID, submission bool) (int32, error) {
	order, err := r.t.q.LatestPostOrder(ctx, sqlc.LatestPostOrderParams{Parent: parent, Stage: stage, Submission: submission})
	return order, mapErr(err)
}

func (r *postCreationRepository) ReaderAudience(ctx context.Context, id uuid.UUID, audience string) error {
	r.t.recordAccessChange(accessSubtree, id)
	if audience == "" {
		return mapErr(r.t.q.ClearPostResponseReaderFact(ctx, id))
	}
	return mapErr(r.t.q.PostResponseReaderFact(ctx, sqlc.PostResponseReaderFactParams{Post: id, Audience: audience}))
}

func (r *postCreationRepository) LinkRole(ctx context.Context, role string) (uuid.UUID, error) {
	id, err := r.t.q.PostBlueprintLinkRole(ctx, role)
	return id, mapErr(err)
}

func (r *postCreationRepository) Link(ctx context.Context, owner uuid.UUID, link app.PostBlueprintLink, file *uuid.UUID) error {
	input := []app.LinkInput{{URI: link.URI, Title: link.Title, Description: link.Description, File: file}}
	if err := r.t.admitLinkedFiles(ctx, owner, input); err != nil {
		return err
	}
	n, err := r.t.q.CreatePostLink(ctx, sqlc.CreatePostLinkParams{Owner: owner, Role: link.Role, Uri: input[0].URI,
		Title: input[0].Title, Description: input[0].Description, File: input[0].File, SortOrder: link.SortOrder})
	if err == nil && n != 1 {
		return fmt.Errorf("link role %q: %w", link.Role, domain.ErrInvalid)
	}
	return mapErr(err)
}

func (r *postCreationRepository) CopyFiles(ctx context.Context, owner uuid.UUID, sources []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	if len(sources) == 0 {
		return nil, nil
	}
	ids := slices.SortedFunc(slices.Values(sources), func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	ids = slices.Compact(ids)
	copies, err := r.t.copyTextFiles(ctx, owner, ids)
	if err == nil && len(copies) != len(ids) {
		return nil, domain.ErrForbidden
	}
	return copies, err
}

func (r *postCreationRepository) Labels(ctx context.Context, owner uuid.UUID, ids []uuid.UUID) error {
	return mapErr(r.t.q.PostBlueprintLabels(ctx, sqlc.PostBlueprintLabelsParams{Owner: owner, Ids: ids}))
}

func (r *postCreationRepository) Location(ctx context.Context, owner uuid.UUID, location json.RawMessage) error {
	return mapErr(r.t.q.SetCreatedPostLocation(ctx, sqlc.SetCreatedPostLocationParams{Owner: owner, Location: location}))
}

func (r *postCreationRepository) TemplateBody(ctx context.Context, template, post *uuid.UUID, checkRead bool) (app.PostTemplateSource, error) {
	rows, err := r.t.q.ReadPostTemplateBody(ctx, sqlc.ReadPostTemplateBodyParams{Template: template, Post: post})
	if err != nil {
		return app.PostTemplateSource{}, mapErr(err)
	}
	if len(rows) != 1 {
		return app.PostTemplateSource{}, app.ErrTemplateNotReady
	}
	row := rows[0]
	if checkRead {
		verdict, err := r.EvaluateAuthorization(ctx, []app.AuthorizationDemand{{Target: row.ID, Privilege: "READ"}}, false)
		if err != nil {
			return app.PostTemplateSource{}, err
		}
		if len(verdict) != 1 || !verdict[0].Allowed {
			return app.PostTemplateSource{}, domain.ErrNotFound
		}
	}
	source, err := encodePostTemplateBody(row)
	source.HasDocuments = row.HasDocuments
	return source, err
}

func encodePostTemplateBody(row sqlc.ReadPostTemplateBodyRow) (app.PostTemplateSource, error) {
	framing := cmp.Or(row.BoardFraming, string(row.ContentKind))
	fields := kind.Post(framing).Export(kind.ExportInput{ResponseReaders: row.Audience, RollUp: row.RollUp})
	data := map[string]any{
		"content_kind": row.ContentKind, "settings": json.RawMessage(row.Settings), "comments_enabled": row.CommentsEnabled,
	}
	data["allowed_response_types"] = row.AllowedResponseTypes
	if family := app.PostResponseKind(string(row.ContentKind), row.AllowedResponseTypes); family != "" {
		data["response_kind"] = family
	}
	if row.BoardFraming != "" {
		data["board_framing"] = row.BoardFraming
	}
	if row.ResponseDefaults != nil {
		data["response_defaults"] = json.RawMessage(row.ResponseDefaults)
	}
	policy, err := app.ProjectPostResponsePolicy(row.ResponsePolicy, framing, row.AllowedResponseTypes, fields.ResponseRead)
	if err != nil {
		return app.PostTemplateSource{}, err
	}
	data["response_policy"] = policy
	if row.StartsAt != nil {
		data["starts_at"], data["ends_at"], data["timezone"] = row.StartsAt, row.EndsAt, row.Timezone
	}
	if row.StartsOn != "" {
		data["starts_on"] = row.StartsOn
		if row.EndsOn != "" {
			data["ends_on"] = row.EndsOn
		}
	}
	if fields.RollUp != nil {
		data["roll_up"] = *fields.RollUp
	}
	if row.DueAt != nil {
		data["due_at"] = row.DueAt
	}
	profile := map[string]any{"display_name": row.DisplayName, "tagline": row.Tagline, "description": row.Description}
	if row.Location != nil {
		profile["location"] = json.RawMessage(row.Location)
	}
	root := map[string]any{"key": "post", "type": "post", "parent": nil, "data": data, "profile": profile, "attributes": []any{}}
	body, err := json.Marshal(map[string]any{"v": 1, "root": "post", "nodes": []any{root}})
	return app.PostTemplateSource{ID: row.ID, Body: body, CapturedAt: row.CapturedAt}, err
}

// templateRows are the rows CopyTemplateRows copies of one source, as one read saw them: attributes and labels as
// their inserts take them, visuals and gallery images as AttachFiles does.
type templateRows struct {
	attributes sqlc.InsertTemplateAttributesParams
	labels     sqlc.InsertTemplateLabelsParams
	links      []sqlc.ReadTemplateLinksRow
	files      []uuid.UUID
	slots      []app.PostBlueprintFile
	sets       []sqlc.ReadTemplateRowsRow // a row per clone choice set and choice
	references []app.SourceReference
}

// TemplateRows reads what CopyTemplateRows copies of every owner in one statement: choice sets and labels only for posts
// (a space's are its factory's), references only when its copy inserts them.
func (r *postCreationRepository) TemplateRows(ctx context.Context, owners []uuid.UUID, post, references bool) (map[uuid.UUID]any, error) {
	rows, result := make(map[uuid.UUID]*templateRows, len(owners)), make(map[uuid.UUID]any, len(owners))
	for _, id := range owners {
		rows[id] = &templateRows{}
		result[id] = rows[id]
	}
	read, err := r.t.q.ReadTemplateRows(ctx, sqlc.ReadTemplateRowsParams{Post: post, Owners: owners})
	if err != nil {
		return nil, mapErr(err)
	}
	for _, row := range read {
		copied := rows[row.Owner]
		switch row.Carrier {
		case "attribute":
			in := &copied.attributes
			in.Types, in.AttributeValues = append(in.Types, row.Item), append(in.AttributeValues, row.Value)
		case "label":
			in := &copied.labels
			in.ValueIds, in.SortOrders = append(in.ValueIds, row.Item), append(in.SortOrders, row.SortOrder)
		case "link":
			copied.links = append(copied.links, sqlc.ReadTemplateLinksRow{Role: row.Item, Uri: *row.Name, Title: row.Title,
				Description: row.Description, FileID: row.FileID, SortOrder: row.SortOrder})
		case "visual":
			copied.files, copied.slots = append(copied.files, row.Item), append(copied.slots, app.PostBlueprintFile{Role: *row.Name, Alt: row.Title})
		case "gallery":
			order := int(row.SortOrder)
			copied.files, copied.slots = append(copied.files, row.Item), append(copied.slots, app.PostBlueprintFile{Role: "gallery",
				Alt: row.Title, DisplayName: row.Name, SortOrder: &order, AspectRatio: row.AspectRatio})
		case "choice":
			copied.sets = append(copied.sets, row)
		}
	}
	if references {
		refs, err := r.t.Graph().SourceReferences(ctx, owners)
		for _, ref := range refs {
			rows[ref.Owner].references = append(rows[ref.Owner].references, ref)
		}
		return result, err
	}
	return result, nil
}

// CopyTemplateRows writes a source's rows by value: those a capture observed, else those read here, in a
// template copy's own write.
func (r *postCreationRepository) CopyTemplateRows(ctx context.Context, source app.PostTemplateSource, template *uuid.UUID, destination app.NewEntity) error {
	ctx = fileref.AsCopy(ctx)
	post := destination.Type != "space"
	if source.Rows == nil {
		read, err := r.TemplateRows(ctx, []uuid.UUID{source.ID}, post, post && !source.DeferReferences)
		if err != nil {
			return err
		}
		source.Rows = read[source.ID]
	}
	rows := source.Rows.(*templateRows)
	if attributes := rows.attributes; len(attributes.Types) != 0 {
		attributes.Target, attributes.Author = destination.ID, destination.Author
		if err := r.t.q.InsertTemplateAttributes(ctx, attributes); err != nil {
			return mapErr(err)
		}
	}
	texts, err := r.t.q.OwnerTexts(ctx, sqlc.OwnerTextsParams{Owner: destination.ID})
	if err != nil {
		return mapErr(err)
	}
	bodies := make([]string, 0, len(texts))
	for _, row := range texts {
		bodies = append(bodies, row.Body)
	}
	if err := r.t.referenceCreatedFiles(ctx, destination.ID, bodies...); err != nil {
		return err
	}
	if _, err := r.copyTemplateLinkRows(ctx, destination.ID, destination.Author, slices.Clone(rows.links), ""); err != nil {
		return err // a clone: the link copy rewrites its rows, and a capture's write may run twice (WithTx)
	}
	if err := r.AttachFiles(ctx, destination.ID, rows.files, rows.slots, false); err != nil {
		return err
	}
	if !post {
		return nil // The space factory owns stages, labels and graph references.
	}
	return r.copyPostTemplateRows(ctx, rows, source, template, destination)
}

// copyPostTemplateRows writes a post's own rows: its choice sets, its labels (one of its own set on that set's copy) and,
// unless its space's copy places them, its references, then records a template's use.
func (r *postCreationRepository) copyPostTemplateRows(ctx context.Context, rows *templateRows, source app.PostTemplateSource, template *uuid.UUID, destination app.NewEntity) error {
	copies, err := r.copyTemplateChoices(ctx, rows.sets, destination)
	if err != nil {
		return err
	}
	if labels := rows.labels; len(labels.ValueIds) != 0 {
		labels.Target, labels.ValueIds = destination.ID, slices.Clone(labels.ValueIds) // a capture's write may run twice (WithTx)
		for i, value := range labels.ValueIds {
			labels.ValueIds[i] = cmp.Or(copies[value], value) // its own set's value on that set's copy, a platform one as is
		}
		if err := r.t.q.InsertTemplateLabels(ctx, labels); err != nil {
			return mapErr(err)
		}
	}
	if !source.DeferReferences {
		copied := make([]app.NewReference, 0, len(rows.references))
		for _, ref := range rows.references {
			if ref.Readable {
				copied = append(copied, app.NewReference{Owner: destination.ID, Target: ref.Target, Role: ref.Role, SortOrder: ref.SortOrder})
			}
		}
		if err := r.t.Graph().InsertReferences(ctx, copied); err != nil {
			return err
		}
	}
	if template == nil { // a capture's body post is no use of a template
		return nil
	}
	return mapErr(r.t.q.RecordPostTemplateUse(ctx, sqlc.RecordPostTemplateUseParams{
		Post: destination.ID, Template: *template, CapturedAt: source.CapturedAt}))
}

// copyTemplateChoices creates each source choice set with its choices, in their order, under destination, and answers
// each source choice's copy.
func (r *postCreationRepository) copyTemplateChoices(ctx context.Context, sets []sqlc.ReadTemplateRowsRow, destination app.NewEntity) (map[uuid.UUID]uuid.UUID, error) {
	copies := map[uuid.UUID]uuid.UUID{}
	for i := 0; i < len(sets); {
		first, values := i, []app.ChoiceInput{}
		for ; i < len(sets) && sets[i].Item == sets[first].Item; i++ {
			if c := sets[i]; c.Title != nil { // a set without choices has one row, without a choice
				values = append(values, app.ChoiceInput{Value: *c.Title, Description: c.Description, SortOrder: c.SortOrder, Settings: c.Settings})
			}
		}
		name, settings := *sets[first].Name, sets[first].Value
		if name == "poll_option" {
			var definition map[string]json.RawMessage
			if err := json.Unmarshal(settings, &definition); err != nil {
				return nil, err
			}
			delete(definition, "status")
			delete(definition, "deadline")
			var err error
			settings, err = json.Marshal(definition)
			if err != nil {
				return nil, err
			}
		}
		stored, err := r.t.Graph().Choices(ctx, destination.ID, destination.Author, name, settings, values)
		if err != nil {
			return nil, err
		}
		for _, c := range sets[first:i] {
			if c.Title != nil {
				copies[*c.ID] = stored[*c.Title]
			}
		}
	}
	return copies, nil
}

func (r *postCreationRepository) copyTemplateLinkRows(ctx context.Context, destination, author uuid.UUID, links []sqlc.ReadTemplateLinksRow, text string) (func(string) string, error) {
	// The section and the links share the same per-owner placements.
	if _, err := r.t.ownFileTexts(ctx, destination, []string{text}); err != nil {
		return nil, err
	}
	inputs := make([]app.LinkInput, len(links))
	for i, link := range links {
		inputs[i] = app.LinkInput{URI: link.Uri, File: link.FileID, Title: link.Title, Description: link.Description}
	}
	if err := r.t.admitLinkedFiles(ctx, destination, inputs); err != nil {
		return nil, err
	}
	for i, link := range links {
		in := inputs[i]
		if in.URI == "" {
			continue
		}
		if err := r.t.q.InsertTemplateCopiedLink(ctx, sqlc.InsertTemplateCopiedLinkParams{
			Owner: destination, Author: author, Role: link.Role, Uri: in.URI, Title: in.Title,
			Description: in.Description, SortOrder: link.SortOrder, FileID: in.File,
		}); err != nil {
			return nil, mapErr(err)
		}
	}
	return func(text string) string { return r.t.rewriteFileText(destination, text) }, nil
}

func (r *postCreationRepository) AttachFiles(ctx context.Context, owner uuid.UUID, sources []uuid.UUID, files []app.PostBlueprintFile, reportGallery bool) error {
	if len(sources) == 0 {
		return nil
	}
	readable, err := r.t.ReadableFileSources(ctx, sources)
	if err != nil {
		return err
	}
	if len(readable) != len(sources) {
		return domain.ErrForbidden
	}
	author := app.VerdictActor(ctx)
	copies, err := r.t.copyFileRows(ctx, sqlc.CopyFilesParams{Owner: &owner, Sources: sources, ForUse: true, Creator: &author})
	if err != nil {
		return err
	}
	if len(copies) != len(sources) {
		return domain.ErrForbidden
	}
	var gallery []galleryItem
	attached := make([]uuid.UUID, 0, len(copies))
	for _, occurrence := range copies {
		file := files[occurrence.Position-1]
		id := occurrence.Copy
		attached = append(attached, id)
		switch file.Role {
		case "avatar", "banner", "banner_wide", "card":
			if err := r.t.setProfileSlot(ctx, owner, file.Role, id, file.Alt); err != nil {
				return err
			}
		case "gallery":
			var display string
			if file.DisplayName != nil {
				display = *file.DisplayName
			}
			gallery = append(gallery, galleryItem{File: id, Order: int32Pointer(file.SortOrder), Alt: file.Alt,
				Name: display, AspectRatio: file.AspectRatio, reportImage: reportGallery && strings.HasPrefix(occurrence.Mime, "image/")})
		case "attachment":
		default:
			return domain.ErrInvalid
		}
	}
	events, err := r.t.setGalleryItems(ctx, owner, author, gallery)
	if err != nil {
		return err
	}
	if err := ownFiles(ctx, r.t.q, sqlc.ReferenceAdmittedFilesParams{Owner: owner, Files: attached}); err != nil {
		return err
	}
	return r.t.Enqueue(ctx, events)
}
