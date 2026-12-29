package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/fileref"
	"github.com/alkem-io/server-go/internal/kind"
)

const nilUUID = "00000000-0000-0000-0000-000000000000"

type actorRepo struct {
	s *Store
}

// UpdateActor patches profile text, the type-specific identity columns, the
// handle and the core.tags labels in one transaction. A nil input leaves the
// column unchanged (COALESCE); email/kratos id are never written here.
func (r *actorRepo) UpdateActor(ctx context.Context, in app.UpdateActorInput) error {
	err := r.s.inTx(ctx, r.s.source, func(ctx context.Context, tx *pgscope.View) error {
		bound := r.s.BindView(tx)
		kind, err := bound.q.ActorKind(ctx, in.ID)
		if err != nil {
			return err
		}
		if in.Profile != nil && in.Profile.DisplayName != nil {
			if err := bound.checkActorDisplayName(ctx, kind.EntityType, in.ID, *in.Profile.DisplayName); err != nil {
				return err
			}
		}
		events, err := writeProfilePatch(ctx, bound, in.ID, in.Profile)
		if err != nil {
			return err
		}
		for _, step := range []func(context.Context) error{
			func(ctx context.Context) error { return updateIdentity(ctx, tx, in.ID, kind, in.Fields) },
			func(ctx context.Context) error {
				err := renameActor(ctx, tx, in.ID, in.Handle)
				if kind.EntityType == sqlc.AuthzEntityTypeSpace { // a space answers a taken handle as updateSpace does
					return spaceHandleTaken(err)
				}
				return err
			},
			func(ctx context.Context) error { return replaceTags(ctx, tx, in.ID, in.Tags) },
			func(ctx context.Context) error {
				return bound.writeAttributes(ctx, in.ID, in.Author, in.Facets)
			},
		} {
			if err := step(ctx); err != nil {
				return err
			}
		}
		if (in.Profile != nil || in.Tags != nil) && r.s.view == nil { // inside another intent's transaction, that intent's own fact covers the actor
			events = append(events, app.EntityChangedEvent(in.ID, nil, nil))
		}
		return (&transaction{BoundStore: bound}).Enqueue(ctx, events)
	})
	return mapErr(err)
}

func (s *BoundStore) checkActorDisplayName(ctx context.Context, actorType sqlc.AuthzEntityType, id uuid.UUID, name string) error {
	conflict, err := s.q.ActorDisplayNameConflict(ctx, sqlc.ActorDisplayNameConflictParams{
		ActorType: actorType, ActorID: id, DisplayName: name,
	})
	if err == nil && conflict {
		return fmt.Errorf("display name is already in use: %w", domain.ErrConflict)
	}
	return err
}

func patchProfile(ctx context.Context, b *BoundStore, id uuid.UUID, p *app.ProfilePatch) error {
	events, err := writeProfilePatch(ctx, b, id, p)
	if err != nil {
		return err
	}
	return (&transaction{b}).Enqueue(ctx, events)
}

// writeProfilePatch writes the About and its inline references and returns its fact for the caller's outbox batch.
func writeProfilePatch(ctx context.Context, b *BoundStore, id uuid.UUID, p *app.ProfilePatch) ([]kind.OutboxEvent, error) {
	if p == nil {
		return nil, nil
	}
	description, err := b.ownProfileDescription(ctx, id, p.Description)
	if err != nil {
		return nil, err
	}
	var address map[string]*string
	if len(p.Location) != 0 {
		if err := json.Unmarshal(p.Location, &address); err != nil {
			return nil, fmt.Errorf("about location: %w", domain.ErrInvalid)
		}
		for key := range address {
			if key != "city" && key != "country" {
				return nil, fmt.Errorf("about location: %w", domain.ErrInvalid)
			}
		}
	}
	params := sqlc.PatchProfileParams{ID: id, DisplayName: p.DisplayName, Tagline: p.Tagline, Description: description}
	changed := false
	write := func(ctx context.Context, observed, next []byte) (int64, error) {
		params.ObservedLocation, params.Location = observed, next
		var err error
		changed, err = b.q.PatchProfile(ctx, params)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 1, err
	}
	written := false
	if len(address) != 0 { // an empty patch names no key and changes nothing
		var err error
		written, err = rewriteStoredJSONRow(ctx, func(ctx context.Context) ([]byte, error) { return b.q.ProfileLocation(ctx, id) },
			func(location map[string]json.RawMessage) (bool, error) { return patchAddress(location, address) }, write)
		if err != nil {
			return nil, err
		}
	}
	if !written {
		if _, err := write(ctx, nil, nil); err != nil {
			return nil, err
		}
	}
	if !changed {
		return nil, nil
	}
	return []kind.OutboxEvent{app.AboutLocationFact(id)}, nil
}

// patchAddress applies an About address patch to the stored location: city and country take the patch's value where it
// names the key and the stored one otherwise, and a changed address replaces the location, dropping the old address's
// coordinates. A stored value that is not a string or null differs from every patch value.
func patchAddress(location map[string]json.RawMessage, patch map[string]*string) (bool, error) {
	address, changed := make(map[string]json.RawMessage, 2), false
	for _, key := range []string{"city", "country"} {
		value, named := patch[key]
		if !named {
			address[key] = location[key]
			continue
		}
		var err error
		if address[key], err = json.Marshal(value); err != nil {
			return false, err
		}
		var stored *string
		same := location[key] == nil && value == nil
		if location[key] != nil && json.Unmarshal(location[key], &stored) == nil {
			same = (stored == nil && value == nil) || (stored != nil && value != nil && *stored == *value)
		}
		changed = changed || !same
	}
	if changed {
		clear(location)
		for key, value := range address {
			if value == nil {
				value = json.RawMessage("null")
			}
			location[key] = value
		}
	}
	return changed, nil
}

func renameActor(ctx context.Context, tx *pgscope.View, id uuid.UUID, handle *string) error {
	if handle == nil {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE entity SET handle=$2,updated_at=now() WHERE id=$1`, id, *handle)
	return err
}

func replaceTags(ctx context.Context, tx *pgscope.View, id uuid.UUID, tags []string) error {
	if tags == nil {
		return nil
	}
	return replaceLabelsByName(ctx, tx, id, "tags", tags)
}

// updateIdentity writes the identity fields the kind declares writable (entity_type_config options.identity_fields:
// field name -> column of the kind's specialization table). A field the kind does not declare, or a value that is not a
// string, is refused (VALIDATION) instead of ignored; a null leaves its column unchanged.
func updateIdentity(ctx context.Context, tx *pgscope.View, id uuid.UUID, kind sqlc.ActorKindRow, fields map[string]any) error {
	if len(fields) == 0 {
		return nil
	}
	var writable map[string]string
	if err := json.Unmarshal(kind.IdentityFields, &writable); err != nil {
		return fmt.Errorf("identity_fields of %s: %w", kind.EntityType, err)
	}
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	assignments := make([]string, 0, len(names))
	args := []any{id}
	for _, name := range names {
		column, declared := writable[name]
		if !declared {
			return fmt.Errorf("field %q is not writable on a %s: %w", name, kind.EntityType, domain.ErrInvalid)
		}
		if fields[name] == nil {
			continue
		}
		text, isText := fields[name].(string)
		if !isText {
			return fmt.Errorf("field %q must be a string: %w", name, domain.ErrInvalid)
		}
		args = append(args, text)
		assignments = append(assignments, fmt.Sprintf("%s = $%d", pgx.Identifier{column}.Sanitize(), len(args)))
	}
	if len(assignments) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, "UPDATE "+pgx.Identifier{*kind.SpecializationTable}.Sanitize()+" SET "+strings.Join(assignments, ", ")+" WHERE id = $1", args...)
	return err
}

// SetLabels replaces an entity's values for one choice set.
func (r *actorRepo) SetLabels(ctx context.Context, in app.SetLabelsInput) error {
	err := r.s.inTx(ctx, r.s.source, func(ctx context.Context, tx *pgscope.View) error {
		var err error
		if in.ChoiceSet != nil {
			err = replaceLabels(ctx, tx, in.Entity, *in.ChoiceSet, in.Values)
		} else {
			err = replaceLabelsByName(ctx, tx, in.Entity, *in.Name, in.Values)
		}
		if err != nil || r.s.view != nil { // inside another intent's transaction, that intent's own fact covers the entity
			return err
		}
		return app.EntityChanged(ctx, &transaction{BoundStore: r.s.BindView(tx)}, in.Entity)
	})
	return mapErr(err)
}

func (s *Store) WithLinks(ctx context.Context, apply func(context.Context, app.LinkRepository, app.Guard) error) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		guard := &app.AuthzGuard{Access: bound.Credentials(), Logger: app.RequestLogger(ctx)}
		return apply(ctx, bound.Actors(), guard)
	})
}

// HandleRenameRequires answers the rename privileges and whether the handle differs from the stored one, a subspace's
// handle among them.
func (r *actorRepo) HandleRenameRequires(ctx context.Context, id uuid.UUID, handle string) ([]string, bool, bool, error) {
	row, err := readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (sqlc.SpaceHandleChangeRow, error) {
		return bound.q.SpaceHandleChange(ctx, sqlc.SpaceHandleChangeParams{ID: id, Handle: handle})
	})
	return row.Privileges, row.ChangingSubspace, row.Changing, err
}

func (r *actorRepo) LinkOwner(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (uuid.UUID, error) {
		return bound.q.LinkOwner(ctx, id)
	})
}

func (r *actorRepo) DeleteLink(ctx context.Context, id, owner uuid.UUID) error {
	return writeOnly(ctx, r.s, func(ctx context.Context, bound *BoundStore) error {
		link, err := bound.q.WritableLink(ctx, sqlc.WritableLinkParams{ID: id, Owner: owner})
		if err != nil {
			return err
		}
		rows, err := bound.q.DeleteUserLink(ctx, sqlc.DeleteUserLinkParams{ID: id, Owner: owner, PreviousFile: link.FileID})
		if err != nil {
			return err
		}
		if rows == 0 {
			return domain.ErrConflict
		}
		if link.FileID != nil {
			return bound.releaseOwnerFiles(ctx, owner, *link.FileID)
		}
		return nil
	})
}

// UpsertLinks creates a set of links, or edits the one link named by ID.
func (r *actorRepo) UpsertLinks(ctx context.Context, owner uuid.UUID, links ...app.LinkInput) error {
	if len(links) == 0 {
		return nil
	}
	return writeOnly(ctx, r.s, func(ctx context.Context, bound *BoundStore) error {
		if len(links) == 1 && links[0].ID != nil {
			return bound.updateUserLink(ctx, links[0])
		}
		author := app.VerdictActor(ctx)
		links = slices.Clone(links)
		for _, in := range links {
			if in.ID != nil {
				return domain.ErrInvalid
			}
		}
		if err := bound.admitLinkedFiles(ctx, owner, links); err != nil {
			return err
		}
		type linkRow struct {
			Role        string     `json:"role"`
			URI         string     `json:"uri"`
			Title       *string    `json:"title"`
			Description *string    `json:"description"`
			File        *uuid.UUID `json:"file_id"`
			Order       *int32     `json:"sort_order"`
		}
		rows := make([]linkRow, len(links))
		for i, in := range links {
			rows[i] = linkRow{Role: in.Role, URI: in.URI, Title: in.Title, Description: in.Description,
				File: in.File, Order: int32Pointer(in.SortOrder)}
		}
		data, err := json.Marshal(rows)
		if err != nil {
			return err
		}
		written, err := bound.q.CreateUserLink(ctx, sqlc.CreateUserLinkParams{Owner: owner, Author: author, Links: data})
		if err == nil && written != int64(len(rows)) {
			return fmt.Errorf("link role is not writable (AKF03): %w", domain.ErrInvalid)
		}
		return mapErr(err)
	})
}

func (s *BoundStore) updateUserLink(ctx context.Context, in app.LinkInput) error {
	role, err := s.q.WritableLinkRole(ctx, sqlc.WritableLinkRoleParams{Owner: in.Owner, Role: in.Role})
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("link role %q is not writable (AKF03): %w", in.Role, domain.ErrInvalid)
	}
	if err != nil {
		return err
	}
	link, err := s.q.WritableLink(ctx, sqlc.WritableLinkParams{ID: *in.ID, Owner: in.Owner})
	if err != nil {
		return err
	}
	if err := s.admitLinkedFile(ctx, &in, link.Uri, link.FileID); err != nil {
		return err
	}
	rows, err := s.q.UpdateUserLink(ctx, sqlc.UpdateUserLinkParams{ID: *in.ID, Owner: in.Owner, Role: role, Uri: in.URI,
		Title: in.Title, Description: in.Description, File: in.File, PreviousFile: link.FileID, SortOrder: int32Pointer(in.SortOrder)})
	if err != nil {
		return err
	}
	if rows == 0 {
		return domain.ErrConflict
	}
	return s.releaseReplacedLinkFile(ctx, in.Owner, link.FileID, in.File)
}

func (s *BoundStore) admitLinkedFile(ctx context.Context, in *app.LinkInput, previousURI string, previous *uuid.UUID) error {
	if in.File == nil && in.URI == previousURI {
		in.File = previous
	}
	input := []app.LinkInput{*in}
	if err := s.admitLinkedFiles(ctx, in.Owner, input); err != nil {
		return err
	}
	*in = input[0]
	return nil
}

// Admit the URI, any typed attachment and the link text as one owner-bound set.
func (s *BoundStore) admitLinkedFiles(ctx context.Context, owner uuid.UUID, links []app.LinkInput) error {
	var ids []uuid.UUID
	var values []string
	for i := range links {
		link := &links[i]
		if locator, ok := fileref.Parse(link.URI, s.fileOrigin); ok {
			if link.File != nil && *link.File != locator.ID {
				if err := fileref.Reject(ctx, locator.ID); err != nil {
					return err
				}
			}
			link.File = &locator.ID
		}
		if link.File != nil {
			ids = append(ids, *link.File)
		}
		values = append(values, texts(link.Title, link.Description)...)
	}
	linked := ids
	ids = append(ids, s.mentionedFiles(values...)...)
	copies, err := s.admitContentFiles(ctx, owner, ids, linked)
	if err != nil {
		return err
	}
	if err := s.placeRepeatedLinkUses(ctx, owner, links, copies); err != nil {
		return err
	}
	for i := range links {
		link := &links[i]
		link.Title = s.rewriteTextPointer(owner, link.Title)
		link.Description = s.rewriteTextPointer(owner, link.Description)
	}
	return nil
}

// A repeated foreign attachment has an independently addressable link occurrence.
func (s *BoundStore) placeRepeatedLinkUses(ctx context.Context, owner uuid.UUID, links []app.LinkInput, copies map[uuid.UUID]uuid.UUID) error {
	seen := make(map[uuid.UUID]bool)
	destinations := make([]uuid.UUID, len(links))
	var repeated []uuid.UUID
	var positions []int
	for i, link := range links {
		if link.File == nil {
			continue
		}
		source := *link.File
		destinations[i] = copies[source]
		if copies[source] != uuid.Nil && copies[source] != source && seen[source] {
			repeated = append(repeated, source)
			positions = append(positions, i)
		}
		seen[source] = true
	}
	if len(repeated) != 0 {
		if err := s.copyRepeatedLinkUses(ctx, owner, repeated, positions, destinations); err != nil {
			return err
		}
	}
	for i := range links {
		link := &links[i]
		if link.File != nil {
			if locator, ok := fileref.Parse(link.URI, s.fileOrigin); ok {
				link.URI = locator.Link(destinations[i])
			}
			link.File = nilID(destinations[i])
		}
	}
	return nil
}

func (s *BoundStore) copyRepeatedLinkUses(ctx context.Context, owner uuid.UUID, sources []uuid.UUID, positions []int, destinations []uuid.UUID) error {
	author := app.VerdictActor(ctx)
	rows, err := s.copyFileRows(ctx, sqlc.CopyFilesParams{Owner: &owner, Sources: sources, Creator: &author, ForLinks: true})
	if err != nil {
		return err
	}
	if len(rows) != len(sources) {
		return domain.ErrNotFound
	}
	files := make([]uuid.UUID, len(rows))
	for _, row := range rows {
		destinations[positions[row.Position-1]], files[row.Position-1] = row.Copy, row.Copy
	}
	return ownFiles(ctx, s.q, sqlc.ReferenceAdmittedFilesParams{Owner: owner, Files: files})
}

func nilID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

func (s *BoundStore) releaseReplacedLinkFile(ctx context.Context, owner uuid.UUID, previous, next *uuid.UUID) error {
	if previous == nil || next != nil && *previous == *next {
		return nil
	}
	return s.releaseOwnerFiles(ctx, owner, *previous)
}

// ── shared label helpers ──────────────────────────────────────────────────────

// replaceLabelsByName replaces the entity's values of the core attribute name: its labels in every choice set of that
// attribute go, as the reads take them all (an imported tag list sits in its owner's own set,
// cmd/importer/about/children_write.sql:25-36), and the values are labelled in the attribute's global instance, found
// or created.
func replaceLabelsByName(ctx context.Context, tx *pgscope.View, entityID uuid.UUID, name string, values []string) error {
	var attrTypeID uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM attribute_type WHERE namespace='core' AND name=$1 AND kind='choice_set'`, name).Scan(&attrTypeID); err != nil {
		return err
	}
	var choiceSetID uuid.UUID
	if err := tx.QueryRow(ctx, `WITH ins AS (
			INSERT INTO choice_set (attribute_type_id, owner_entity_id, name) VALUES ($1, NULL, 'default')
			ON CONFLICT (attribute_type_id, COALESCE(owner_entity_id,'`+nilUUID+`'::uuid), name) DO NOTHING
			RETURNING id)
		SELECT id FROM ins
		UNION ALL SELECT id FROM choice_set WHERE attribute_type_id=$1 AND owner_entity_id IS NULL AND name='default'
		LIMIT 1`, attrTypeID).Scan(&choiceSetID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM label WHERE entity_id=$1 AND actor_id IS NULL AND value_id IN (
		SELECT c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id WHERE s.attribute_type_id=$2)`, entityID, attrTypeID); err != nil {
		return err
	}
	return writeLabels(ctx, tx, entityID, choiceSetID, values)
}

// replaceLabels sets the entity's (actor-independent) labels for a choice set to
// exactly the given values, creating choice rows on demand.
func replaceLabels(ctx context.Context, tx *pgscope.View, entityID, choiceSetID uuid.UUID, values []string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM label WHERE entity_id=$1 AND actor_id IS NULL
		AND value_id IN (SELECT id FROM choice WHERE choice_set_id=$2)`, entityID, choiceSetID); err != nil {
		return err
	}
	return writeLabels(ctx, tx, entityID, choiceSetID, values)
}

func writeLabels(ctx context.Context, tx *pgscope.View, entityID, choiceSetID uuid.UUID, values []string) error {
	for i, val := range values {
		var valueID uuid.UUID
		if err := tx.QueryRow(ctx, `WITH ins AS (
				INSERT INTO choice (choice_set_id, value) VALUES ($1,$2)
				ON CONFLICT (choice_set_id, value) DO NOTHING RETURNING id)
			SELECT id FROM ins UNION ALL SELECT id FROM choice WHERE choice_set_id=$1 AND value=$2 LIMIT 1`,
			choiceSetID, val).Scan(&valueID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO label (entity_id, value_id, sort_order) VALUES ($1,$2,$3)
			ON CONFLICT (entity_id, value_id, COALESCE(actor_id,'`+nilUUID+`'::uuid)) DO UPDATE SET sort_order=EXCLUDED.sort_order`,
			entityID, valueID, i); err != nil {
			return err
		}
	}
	return nil
}
