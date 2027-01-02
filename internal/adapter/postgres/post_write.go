package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

type postWriteRepository struct{ t *transaction }

func (t *transaction) Posts() app.PostWriteRepository { return &postWriteRepository{t: t} }

func (r *postWriteRepository) State(ctx context.Context, _, id uuid.UUID, privileges ...string) (*app.PostWriteState, error) {
	rows, err := r.t.q.PostWriteState(ctx, sqlc.PostWriteStateParams{ID: id, Privileges: privileges})
	if err != nil {
		return nil, mapErr(err)
	}
	if len(rows) == 0 {
		return nil, domain.ErrNotFound
	}
	post := rows[0]
	state := &app.PostWriteState{
		ID: post.ID, Parent: post.ParentID, Kind: string(post.ContentKind),
		Author: post.CreatedBy, ParentType: string(post.ParentType), Stage: post.StageID, ResponsePolicy: post.ResponsePolicy,
		Status: post.Status, BoardFraming: post.BoardFraming, AllowedResponseTypes: post.AllowedResponseTypes,
		ResponseDocumentType: post.ResponseDocumentType, ResponseDefaults: post.ResponseDefaults, Authoring: post.AuthoringScopeID != nil, OccurredAt: post.OccurredAt,
	}
	if post.RootSpace != uuid.Nil {
		state.RootSpace = &post.RootSpace
	}
	if post.SpaceID != uuid.Nil {
		state.Space = &post.SpaceID
	}
	if err := json.Unmarshal(post.Settings, &state.Settings); err != nil {
		return nil, fmt.Errorf("post settings: %w", err)
	}
	for _, row := range rows {
		if row.Privilege != "" {
			state.Privileges = append(state.Privileges, row.Privilege)
		}
	}
	return state, nil
}

func (r *postWriteRepository) StatusTransition(ctx context.Context, status, event string) (app.PostTransition, error) {
	row, err := r.t.q.PostStatusTransition(ctx, sqlc.PostStatusTransitionParams{Status: status, Event: event})
	if err != nil {
		return app.PostTransition{}, mapErr(err)
	}
	return app.PostTransition{To: row.ToState, Control: string(row.Control), Privilege: string(row.Privilege.AuthzPrivilege)}, nil
}

//nolint:gocyclo // one linear write transaction updates the post, its profile, and its file references and labels in order.
func (r *postWriteRepository) Update(ctx context.Context, id uuid.UUID, input app.UpdatePostInput) error {
	var settings []byte
	var err error
	if input.Settings != nil {
		if settings, err = json.Marshal(input.Settings); err != nil {
			return err
		}
	}
	policy := input.StoredResponsePolicy
	prepared, err := ownTexts(ctx, r.t.BoundStore, id, settings, []byte(input.StoredDefaults))
	if err != nil {
		return err
	}
	settings, defaults := prepared[0], prepared[1]
	if input.Settings == nil {
		settings = nil
	}
	if input.StoredDefaults == nil {
		defaults = nil
	}
	if input.ContentKind != "" || input.CommentsEnabled != nil || input.BoardFraming != "" {
		r.t.recordAccessChange(accessSubtree, id)
	}
	if input.ContentKind != "" || input.AllowedResponseTypes != nil {
		if err := r.t.q.SetTemplatePostKinds(ctx, sqlc.SetTemplatePostKindsParams{ID: id,
			ContentKind:          sqlc.NullAuthzEntityKind{AuthzEntityKind: sqlc.AuthzEntityKind(input.ContentKind), Valid: input.ContentKind != ""},
			AllowedResponseTypes: input.AllowedResponseTypes, ResponsePolicy: policy,
		}); err != nil {
			return mapErr(err)
		}
		policy = nil
	}
	if input.BoardFraming != "" {
		if err := r.t.q.SetPostBoardFraming(ctx, sqlc.SetPostBoardFramingParams{Post: id, Framing: input.BoardFraming}); err != nil {
			return mapErr(err)
		}
	}
	if err := r.t.q.UpdatePostFields(ctx, sqlc.UpdatePostFieldsParams{ID: id, Settings: settings, ResponsePolicy: policy,
		ResponseDefaults: defaults, CommentsEnabled: input.CommentsEnabled,
	}); err != nil {
		return mapErr(err)
	}
	if p := input.Profile; p != nil {
		if err := r.updateProfile(ctx, id, *p); err != nil {
			return err
		}
	}
	if input.Tags != nil {
		if err := replaceLabelsByName(ctx, r.t.db, id, "tags", input.Tags); err != nil {
			return mapErr(err)
		}
	}
	return nil
}

func (r *postWriteRepository) updateProfile(ctx context.Context, id uuid.UUID, profile app.ProfilePatch) error {
	description, err := r.t.ownProfileDescription(ctx, id, profile.Description)
	if err != nil {
		return err
	}
	if err := r.t.q.UpdatePostProfile(ctx, sqlc.UpdatePostProfileParams{ID: id, DisplayName: profile.DisplayName,
		Tagline: profile.Tagline, Description: description, Location: profile.Location}); err != nil {
		return mapErr(err)
	}
	if profile.DisplayName != nil {
		if err := r.t.q.RenamePostRoom(ctx, sqlc.RenamePostRoomParams{Owner: id, Name: *profile.DisplayName}); err != nil {
			return mapErr(err)
		}
	}
	return nil
}

func (r *postWriteRepository) SetPublisher(ctx context.Context, id uuid.UUID, publisher *uuid.UUID, at *time.Time) error {
	rows, err := r.t.q.SetPostPublisher(ctx, sqlc.SetPostPublisherParams{ID: id, Publisher: publisher, PublishedAt: at})
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.ConstraintName == "post_published_by_required" {
		return &app.ValidationError{Message: "publishedBy: required, this post has no publisher yet", Cause: domain.ErrInvalid}
	}
	if err == nil && rows == 0 {
		return domain.ErrInvalid
	}
	return mapErr(err)
}

func (r *postWriteRepository) ApplyStatus(ctx context.Context, id, actor uuid.UUID, status string) (bool, error) {
	rows, err := r.t.q.ApplyPostStatus(ctx, sqlc.ApplyPostStatusParams{ID: id, Actor: actor, Status: status})
	if rows != 0 {
		r.t.recordAccessChange(accessSubtree, id)
	}
	return rows != 0, mapErr(err)
}

func (r *postWriteRepository) Event(ctx context.Context, id uuid.UUID, in app.EventWrite) error {
	if err := r.t.q.SetEventSchedule(ctx, sqlc.SetEventScheduleParams{ID: id, StartsAt: in.StartsAt, EndsAt: in.EndsAt,
		StartsOn: in.StartsOn, EndsOn: in.EndsOn, Timezone: in.Timezone, RollUp: in.RollUp}); err != nil {
		return mapErr(err)
	}
	if in.Type != nil {
		if err := replaceEventType(ctx, r.t.db, id, *in.Type); err != nil {
			return err
		}
	}
	if in.Location != nil {
		location, err := json.Marshal(map[string]string{"city": *in.Location})
		if err != nil {
			return err
		}
		return r.t.PostCreation().Location(ctx, id, location)
	}
	return nil
}

func (r *postWriteRepository) PostChildren(ctx context.Context, parent uuid.UUID) ([]app.PostPlacementRow, error) {
	rows, err := r.t.q.WritePostChildren(ctx, parent)
	slices.SortFunc(rows, func(a, b sqlc.WritePostChildrenRow) int {
		return cmp.Or(cmp.Compare(a.SortOrder, b.SortOrder), slices.Compare(a.ID[:], b.ID[:]))
	})
	out := make([]app.PostPlacementRow, len(rows))
	for i, row := range rows {
		out[i] = app.PostPlacementRow{ID: row.ID, Stage: row.StageID}
	}
	return out, mapErr(err)
}

func (r *postWriteRepository) SetPostOrder(ctx context.Context, ids []uuid.UUID) error {
	return mapErr(r.t.q.SetPostOrder(ctx, ids))
}

func (r *postWriteRepository) Move(ctx context.Context, id, parent uuid.UUID, stage, transferRoot *uuid.UUID, reparent bool) error {
	if reparent {
		if err := r.t.q.MovePostParent(ctx, sqlc.MovePostParentParams{ID: id, Parent: parent}); err != nil {
			return mapErr(err)
		}
	}
	if reparent {
		r.t.recordAccessChange(accessSubtree, id)
	}
	if err := r.t.q.MovePostPlacement(ctx, sqlc.MovePostPlacementParams{ID: id, Parent: parent, Stage: stage}); err != nil {
		return mapErr(err)
	}
	if err := r.t.q.TouchContentOwners(ctx, []uuid.UUID{id, parent}); err != nil {
		return mapErr(err)
	}
	if transferRoot != nil {
		if err := r.t.q.RescopeMovedPostActivity(ctx, sqlc.RescopeMovedPostActivityParams{Post: id, Scope: parent, Root: *transferRoot}); err != nil {
			return mapErr(err)
		}
	}
	return app.EntitySubtreesChanged(ctx, r.t, id)
}

func (r *postWriteRepository) TransferChecks(ctx context.Context, post, destination uuid.UUID, kind app.AuthorizationEntityKind) (bool, bool, error) {
	row, err := r.t.q.PostTransferChecks(ctx, sqlc.PostTransferChecksParams{Post: post, Destination: destination, Kind: sqlc.AuthzEntityKind(kind)})
	return row.Eligible, row.Entitled, mapErr(err)
}

func (r *postWriteRepository) RetirementTree(ctx context.Context, ids ...uuid.UUID) ([]app.PostRetirementNode, error) {
	rows, err := r.t.q.PostRetirementTree(ctx, ids)
	slices.SortFunc(rows, func(a, b sqlc.PostRetirementTreeRow) int {
		return cmp.Or(cmp.Compare(b.Depth, a.Depth), slices.Compare(a.ID[:], b.ID[:]))
	})
	tree := make([]app.PostRetirementNode, len(rows))
	for i, row := range rows {
		tree[i] = app.PostRetirementNode{ID: row.ID, Type: string(row.EntityType), Depth: row.Depth}
	}
	return tree, mapErr(err)
}

func (r *postWriteRepository) Tombstone(ctx context.Context, nodes []app.PostRetirementNode) error {
	ids := make([]uuid.UUID, len(nodes))
	for i, node := range nodes {
		ids[i] = node.ID
	}
	if err := r.removeRetiredPostFiles(ctx, ids); err != nil {
		return err
	}
	if err := r.t.q.ClearRetiredPostContent(ctx, ids); err != nil {
		return mapErr(err)
	}
	// The hierarchy check admits retirement under a live parent. Retire
	// each level before its parents; siblings can share one update.
	for first := 0; first < len(nodes); {
		end := first + 1
		for end < len(nodes) && nodes[end].Depth == nodes[first].Depth {
			end++
		}
		if err := r.t.q.TombstoneRetiredPosts(ctx, ids[first:end]); err != nil {
			return mapErr(err)
		}
		first = end
	}
	if err := r.t.q.RemoveRetiredPostDetails(ctx, ids); err != nil {
		var fk *pgconn.PgError
		if errors.As(err, &fk) && fk.Code == "23503" &&
			slices.Contains([]string{"template_default_template_id_fkey", "stage_template_default_template_id_fkey"}, fk.ConstraintName) {
			return domain.ErrConflict
		}
		return mapErr(err)
	}
	// The root tombstones still cover the retired descendants.
	for _, node := range nodes {
		if node.Depth == 0 {
			r.t.recordAccessChange(accessSubtree, node.ID)
		}
	}
	return mapErr(r.t.q.ClearRetiredPostChoices(ctx, ids))
}

func (r *postWriteRepository) removeRetiredPostFiles(ctx context.Context, ids []uuid.UUID) error {
	if err := r.t.q.ReleaseRetiredPostMedia(ctx, ids); err != nil {
		return mapErr(err)
	}
	if err := r.t.q.DeleteRetiredPostLinks(ctx, ids); err != nil {
		return mapErr(err)
	}
	files, err := r.t.q.PostRetirementFiles(ctx, ids)
	if err != nil {
		return mapErr(err)
	}
	if len(files) > 0 {
		if err := r.t.q.DetachFileReferences(ctx, sqlc.DetachFileReferencesParams{Ids: files}); err != nil {
			return mapErr(err)
		}
		if _, err := r.t.q.DeleteFileRows(ctx, files); err != nil {
			return mapErr(err)
		}
	}
	return nil
}

func (s *Store) CompilePostEditSchemas(ctx context.Context) (*kind.Schemas, error) {
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.PostEditKindsRow, error) {
		return bound.q.PostEditKinds(ctx)
	})
	if err != nil {
		return nil, mapErr(err)
	}
	schemas := make(map[string][]byte)
	for _, row := range rows {
		var options struct {
			Schema json.RawMessage `json:"edit_schema"`
		}
		if err := json.Unmarshal(row.Options, &options); err != nil {
			return nil, err
		}
		if len(options.Schema) > 0 && string(options.Schema) != "null" {
			schemas["post_edit/"+string(row.Kind)] = options.Schema
		}
	}
	return kind.CompileSchemas(schemas)
}

func (r *postWriteRepository) EditContent(ctx context.Context, owner uuid.UUID, role string, content map[string]any) error {
	link, err := r.t.q.PostContentLink(ctx, sqlc.PostContentLinkParams{Owner: owner, Role: role})
	if err != nil {
		return mapErr(err)
	}
	params := sqlc.ApplyPostContentLinkParams{ID: link.ID}
	in := app.LinkInput{Owner: owner, URI: link.Uri, File: link.FileID}
	uri, uriPresent := content["uri"].(string)
	if uriPresent {
		in.URI, in.File = uri, nil
	}
	if title, present := content["title"]; present {
		params.TitleSet = true
		if value, ok := title.(string); ok {
			in.Title = &value
		}
	}
	if err := r.t.admitLinkedFile(ctx, &in, link.Uri, link.FileID); err != nil {
		return err
	}
	params.Title = in.Title
	params.Uri, params.File, params.PreviousFile = &in.URI, in.File, link.FileID
	rows, err := r.t.q.ApplyPostContentLink(ctx, params)
	if err != nil {
		return mapErr(err)
	}
	if rows == 0 {
		return domain.ErrConflict
	}
	return r.t.releaseReplacedLinkFile(ctx, owner, link.FileID, params.File)
}

func (r *postWriteRepository) PostFramingDocuments(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
	docs, err := r.t.q.PostFramingDocuments(ctx, id)
	return docs, mapErr(err)
}

func (r *postWriteRepository) ClearPostCarriers(ctx context.Context, id uuid.UUID, changes app.PostCarrierChanges) ([]uuid.UUID, error) {
	files, err := r.t.q.ClearPostCarriers(ctx, sqlc.ClearPostCarriersParams{ID: id, Framing: changes.Framing,
		Poll: changes.Poll, Gallery: changes.Gallery, Links: changes.Links, Cta: changes.CTA})
	return files, mapErr(err)
}

// replaceEventType sets an event's type to one value of the platform's core.event_type vocabulary (seeded on the platform,
// migration 0001's event_type rows), where imported events have it too. Every earlier type label of the event goes,
// whichever event_type choice set it was in, so an imported type never survives an edit. A value outside the vocabulary is
// invalid.
func replaceEventType(ctx context.Context, tx *pgscope.View, event uuid.UUID, value string) error {
	var choice uuid.UUID
	err := tx.QueryRow(ctx, `SELECT c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id
 JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE a.namespace='core' AND a.name='event_type' AND s.owner_entity_id=platform_id() AND c.value=$1`, value).Scan(&choice)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("event type %q: %w", value, domain.ErrInvalid)
	}
	if err != nil {
		return mapErr(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM label WHERE entity_id=$1 AND actor_id IS NULL AND value_id IN (
 SELECT c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE a.namespace='core' AND a.name='event_type')`, event); err != nil {
		return mapErr(err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO label(entity_id,value_id,sort_order) VALUES($1,$2,0)`, event, choice)
	return mapErr(err)
}

func (r *postWriteRepository) ReleasePostFiles(ctx context.Context, owner uuid.UUID, files []uuid.UUID) error {
	return r.t.releaseOwnerFiles(ctx, owner, files...)
}
