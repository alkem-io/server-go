package postgres

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

type graphCreationTx struct{ *transaction }

func (t *graphCreationTx) ActorWrites() app.ActorGraphWrites { return t.Actors() }

func (s *Store) WithCreation(ctx context.Context, fn func(context.Context, app.CreationTx) error) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		if err := fn(ctx, &graphCreationTx{&transaction{BoundStore: bound}}); err != nil {
			return err
		}
		return mapErr(bound.subspaceAdmins.follow(ctx, bound))
	})
}

func (t *graphCreationTx) User(ctx context.Context, id, account, author uuid.UUID, in app.NewUser) error {
	return t.q.InsertGraphUser(ctx, sqlc.InsertGraphUserParams{
		ID: id, Account: account, Author: author, Email: in.Email, FirstName: in.FirstName, LastName: in.LastName, DisplayName: in.Profile.Name,
	})
}

func (t *graphCreationTx) Organization(ctx context.Context, in app.NewEntity, account uuid.UUID, details *app.OrganizationDetails) error {
	params := sqlc.InsertGraphOrganizationParams{ID: in.ID, Account: account, Author: in.Author, Handle: in.Handle,
		DisplayName: in.Profile.Name, Tagline: in.Profile.Tagline, Description: in.Profile.Description}
	if details != nil {
		if err := t.checkActorDisplayName(ctx, sqlc.AuthzEntityTypeOrganization, in.ID, in.Profile.Name); err != nil {
			return err
		}
		params.LegalName, params.Domain, params.Website, params.ContactEmail = details.LegalName, details.Domain, details.Website, details.ContactEmail
		params.PublicCreate = true
	}
	if err := t.q.InsertGraphOrganization(ctx, params); err != nil {
		return err
	}
	return t.referenceCreatedFiles(ctx, in.ID, texts(in.Profile.Description)...)
}

func (t *graphCreationTx) BlueprintAsset(ctx context.Context, id uuid.UUID, digest string, size int64) error {
	rows, err := t.q.ReadBlueprintAsset(ctx, id)
	if err != nil {
		return mapErr(err)
	}
	if len(rows) == 0 {
		return domain.ErrForbidden
	}
	file := rows[0]
	if hex.EncodeToString(file.ContentHash) != digest || file.Size != size {
		return domain.ErrInvalid
	}
	// Copy and attach reuse the same file-source admission within this transaction.
	if t.sourceRead == nil {
		t.sourceRead = make(map[uuid.UUID]bool)
	}
	t.sourceRead[id] = true
	return nil
}

func (t *graphCreationTx) Pack(ctx context.Context, in app.NewEntity, pack app.NewPack) error {
	detail, err := json.Marshal(map[string]any{"listed": pack.Listed, "discovery_scope": pack.DiscoveryScope})
	if err != nil {
		return err
	}
	if err := t.q.InsertGraphPack(ctx, sqlc.InsertGraphPackParams{ID: in.ID, Parent: in.Parent, Author: in.Author, Handle: in.Handle,
		DisplayName: &in.Profile.Name, Tagline: in.Profile.Tagline, Description: in.Profile.Description, Detail: detail}); err != nil {
		return err
	}
	return t.referenceCreatedFiles(ctx, in.ID, texts(in.Profile.Description)...)
}

func (t *graphCreationTx) Contributor(ctx context.Context, in app.NewEntity, persona, knowledge uuid.UUID, input app.NewContributor) error {
	if err := t.q.InsertGraphContributor(ctx, sqlc.InsertGraphContributorParams{
		ID: in.ID, Account: in.Parent, Author: in.Author, Handle: in.Handle, DisplayName: in.Profile.Name, Description: in.Profile.Description,
		Persona: persona, Knowledge: knowledge, Engine: input.Engine, Config: input.PersonaConfig, KnowledgeSource: input.KnowledgeKind,
		KnowledgeEntity: input.KnowledgeEntity, Settings: input.Settings, KnowledgeName: input.KnowledgeName,
	}); err != nil {
		return err
	}
	if in.Profile.Tagline != nil {
		if err := patchProfile(ctx, t.BoundStore, in.ID, &app.ProfilePatch{Tagline: in.Profile.Tagline}); err != nil {
			return err
		}
	}
	return t.referenceCreatedFiles(ctx, in.ID, append(texts(in.Profile.Description), string(input.Settings))...)
}

func (t *graphCreationTx) Attribute(ctx context.Context, id, author uuid.UUID, name string, value json.RawMessage) error {
	owned, err := ownTexts(ctx, t.BoundStore, id, value)
	if err != nil {
		return err
	}
	n, err := t.q.InsertGraphAttribute(ctx, sqlc.InsertGraphAttributeParams{ID: id, Author: author, Attribute: name, Value: owned[0]})
	if err == nil && n != 1 {
		return fmt.Errorf("core.%s: %w", name, domain.ErrNotFound)
	}
	return err
}

// AssistantDefaults selects every READ assistant capability for a new user, as legacy (S:user.service.ts:504-510).
func (t *graphCreationTx) AssistantDefaults(ctx context.Context, id uuid.UUID) error {
	_, err := t.q.InsertGraphReadAssistantCapabilities(ctx, id)
	return err
}

func (t *graphCreationTx) Grant(ctx context.Context, grant *credential.Credential) error {
	return t.Credentials().Grant(ctx, grant)
}

func (t *graphCreationTx) Template(ctx context.Context, in app.NewEntity, kind string, settings json.RawMessage) error {
	detail, err := json.Marshal(map[string]any{"kind": kind, "settings": settings})
	if err != nil {
		return err
	}
	if err := t.q.InsertGraphTemplate(ctx, sqlc.InsertGraphTemplateParams{ID: in.ID, Parent: in.Parent, Author: in.Author, Handle: in.Handle,
		DisplayName: &in.Profile.Name, Tagline: in.Profile.Tagline, Description: in.Profile.Description, Detail: detail}); err != nil {
		return err
	}
	return t.referenceCreatedFiles(ctx, in.ID, append(texts(in.Profile.Description), string(settings))...)
}

func (t *graphCreationTx) SetTemplateDefault(ctx context.Context, owner uuid.UUID, slot string, template uuid.UUID) error {
	n, err := t.q.BindGraphTemplateDefault(ctx, sqlc.BindGraphTemplateDefaultParams{Owner: owner, Slot: slot, Template: template})
	if n == 0 && err == nil {
		return domain.ErrConflict
	}
	return err
}

func (t *graphCreationTx) Choices(ctx context.Context, owner, author uuid.UUID, attribute string, settings json.RawMessage, values []app.ChoiceInput) (map[string]uuid.UUID, error) {
	data, err := json.Marshal(append([]app.ChoiceInput{}, values...))
	if err != nil {
		return nil, err
	}
	owned, err := ownTexts(ctx, t.BoundStore, owner, settings, data)
	if err != nil {
		return nil, err
	}
	settings, data = owned[0], owned[1]
	id, err := t.q.InsertGraphChoiceSet(ctx, sqlc.InsertGraphChoiceSetParams{Owner: owner, Attribute: attribute, Settings: settings})
	if err != nil {
		return nil, err
	}
	rows, err := t.q.InsertGraphChoices(ctx, sqlc.InsertGraphChoicesParams{ChoiceSet: id, Author: author, Choices: data})
	if err != nil {
		return nil, err
	}
	result := make(map[string]uuid.UUID, len(rows))
	for _, row := range rows {
		result[row.Value] = row.ID
	}
	for _, choice := range values {
		if alias := t.rewriteFileText(owner, choice.Value); alias != choice.Value {
			result[choice.Value] = result[alias]
		}
	}
	return result, nil
}

func (t *graphCreationTx) SpaceTemplate(ctx context.Context, parent uuid.UUID, slot string, template *uuid.UUID) (app.SpaceTemplate, error) {
	row, err := t.q.GraphSpaceTemplate(ctx, sqlc.GraphSpaceTemplateParams{Parent: parent, Slot: slot, Template: template})
	return app.SpaceTemplate{ID: row.ID, Kind: row.Kind, Ready: row.Ready}, mapErr(err)
}

func (t *graphCreationTx) SpaceBodies(ctx context.Context, parent uuid.UUID, root *uuid.UUID, includeDescendants, includePosts bool) ([]app.SourceSpace, error) {
	rows, err := t.q.GraphSpaceBodies(ctx, sqlc.GraphSpaceBodiesParams{Parent: parent, Root: root, IncludeDescendants: includeDescendants, IncludePosts: includePosts})
	if err != nil {
		return nil, mapErr(err)
	}
	var spaces []app.SourceSpace
	for _, row := range rows {
		if row.Carrier == "space" {
			spaces = append(spaces, app.SourceSpace{ID: row.Owner, Parent: row.Parent, Body: app.SpaceBody{
				Profile:  app.CreationProfile{Name: row.Name, Tagline: row.Tagline, Description: row.Description},
				Settings: row.Settings, Flow: row.Flow, CurrentStage: row.CurrentStage, Facts: make(map[string]any),
			}})
			continue
		}
		body := &spaces[len(spaces)-1].Body
		switch row.Carrier {
		case "tag":
			body.Tags = append(body.Tags, row.Name)
		case "fact":
			if row.FactBoolean != nil {
				body.Facts[row.Name] = *row.FactBoolean
			} else {
				body.Facts[row.Name] = row.Description
			}
		case "stage":
			body.Stages = append(body.Stages, app.ChoiceInput{Value: row.Name, Description: row.Description, SortOrder: row.SortOrder, Settings: row.Settings})
		case "post":
			post := app.SpaceBodyPost{Source: row.Item, Stage: row.Name, SortOrder: row.SortOrder}
			if row.Handle != nil {
				post.Handle = *row.Handle
			}
			body.Posts = append(body.Posts, post)
		}
	}
	return spaces, nil
}

func (t *graphCreationTx) SpaceAdmission(ctx context.Context, gate, parent, template, actor uuid.UUID, account *uuid.UUID) (app.SpaceAdmission, error) {
	row, err := t.q.GraphSpaceAdmission(ctx, sqlc.GraphSpaceAdmissionParams{Target: gate, Parent: parent, Template: template, Actor: actor, Account: account})
	admission := app.SpaceAdmission{TargetType: row.TargetType, Allowed: row.Allowed, Readable: row.Readable, Live: row.Live, Member: row.Member,
		Chain: int(row.Chain), Full: row.Full}
	if row.MaxDepth != nil {
		depth := int(*row.MaxDepth)
		admission.MaxDepth = &depth
	}
	if row.Host != uuid.Nil {
		admission.Host = &row.Host
	}
	return admission, mapErr(err)
}

func (t *graphCreationTx) SpacePlans(ctx context.Context, account uuid.UUID) ([]app.SpacePlan, error) {
	rows, err := t.q.GraphSpacePlans(ctx, account)
	plans := make([]app.SpacePlan, len(rows))
	for i, row := range rows {
		plans[i] = app.SpacePlan{ID: row.ID, Available: row.Available}
	}
	return plans, mapErr(err)
}

// spaceHandleTaken names a uq_entity_handle violation as the requested space handle being taken. The caller's statement
// writes that one handle, on a space, so the index can only name it; createSpace and updateSpace answer alike.
func spaceHandleTaken(err error) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.ConstraintName == "uq_entity_handle" {
		return fmt.Errorf("%w: %w", app.ErrSpaceHandleTaken, err)
	}
	return err
}

func (t *graphCreationTx) Space(ctx context.Context, in app.NewEntity, account, origin *uuid.UUID, body app.SpaceBody, creatorRoles bool) error {
	facts, err := json.Marshal(body.Facts)
	if err != nil {
		return err
	}
	if err := t.q.InsertGraphSpace(ctx, sqlc.InsertGraphSpaceParams{
		ID: in.ID, Parent: in.Parent, Author: in.Author, Handle: in.Handle, DisplayName: in.Profile.Name, Tagline: in.Profile.Tagline,
		Account: account, Origin: origin, Settings: body.Settings, Facts: facts, CreatorRoles: creatorRoles,
	}); err != nil {
		// The space is the only handled row this statement inserts, so the handle index names the requested handle.
		// A minted handle that lost a race is not the caller's to change: it stays a plain conflict.
		if in.Handle != nil {
			return spaceHandleTaken(err)
		}
		return err
	}
	if creatorRoles && account == nil { // the creator of a subspace administers it, so it holds inviter on its parent
		t.subspaceAdmins.pair(in.Author, in.Parent)
	}
	return t.referenceCreatedFiles(ctx, in.ID, string(body.Settings))
}

func (t *graphCreationTx) SpaceCopy(ctx context.Context, id, parent uuid.UUID, description *string) error {
	if description != nil {
		owned, err := ownTexts(ctx, t.BoundStore, id, *description)
		if err != nil {
			return err
		}
		description = &owned[0]
	}
	if err := t.q.SetGraphSpaceCopy(ctx, sqlc.SetGraphSpaceCopyParams{ID: id, Parent: parent, Description: description}); err != nil {
		return err
	}
	return nil
}

func (t *graphCreationTx) Labels(ctx context.Context, entity uuid.UUID, tags []string) error {
	if len(tags) == 0 {
		return nil
	}
	name := "tags" // the served label write (setLabels), in this transaction
	return t.Actors().SetLabels(ctx, app.SetLabelsInput{Entity: entity, Name: &name, Values: tags})
}

func (t *graphCreationTx) SourceKeys(ctx context.Context, source uuid.UUID) (map[uuid.UUID]string, error) {
	rows, err := t.q.GraphSourceKeys(ctx, source)
	keys := make(map[uuid.UUID]string, len(rows))
	for _, row := range rows {
		keys[row.ID] = row.Key
	}
	return keys, mapErr(err)
}

func (t *graphCreationTx) SourceReferences(ctx context.Context, owners []uuid.UUID) ([]app.SourceReference, error) {
	rows, err := t.q.GraphSourceReferences(ctx, owners)
	references := make([]app.SourceReference, len(rows))
	for i, row := range rows {
		references[i] = app.SourceReference{Owner: row.Owner, Target: row.Target, Role: row.Role, TargetType: row.TargetType,
			SortOrder: row.SortOrder, Position: row.Position, Readable: row.Readable}
		if err := json.Unmarshal(row.TargetTypes, &references[i].TargetTypes); row.TargetTypes != nil && err != nil {
			return nil, err
		}
	}
	return references, mapErr(err)
}

func (t *graphCreationTx) OrganizationAccount(ctx context.Context, organization, actor uuid.UUID) (*uuid.UUID, bool, error) {
	rows, err := t.q.GraphOrganizationAccount(ctx, sqlc.GraphOrganizationAccountParams{Organization: organization, Actor: actor})
	if err != nil || len(rows) == 0 {
		return nil, false, mapErr(err)
	}
	return &rows[0].Account, rows[0].Held, nil
}

func (t *graphCreationTx) InsertReferences(ctx context.Context, references []app.NewReference) error {
	if len(references) == 0 {
		return nil
	}
	rows, err := json.Marshal(references)
	if err != nil {
		return err
	}
	return t.q.InsertGraphReferences(ctx, rows)
}

func (t *graphCreationTx) SetPostComments(ctx context.Context, id uuid.UUID, enabled bool) error {
	return t.q.SetCreatedPostComments(ctx, sqlc.SetCreatedPostCommentsParams{ID: id, Enabled: enabled})
}

func (t *graphCreationTx) LastSpacePostOrder(ctx context.Context, space uuid.UUID) (int32, error) {
	order, err := t.q.LastSpacePostOrder(ctx, space)
	return order, mapErr(err)
}

func (t *graphCreationTx) BodyPost(ctx context.Context, in app.NewEntity, stage *uuid.UUID, post app.SpaceBodyPost) error {
	if post.AllowedResponseTypes == nil {
		post.AllowedResponseTypes = []string{}
	}
	detail := map[string]any{
		"stage_id": stage, "content_kind": post.Kind, "allowed_response_types": post.AllowedResponseTypes, "sort_order": post.SortOrder,
		"settings": post.Settings, "response_policy": post.ResponsePolicy, "response_defaults": post.ResponseDefaults,
		"due_at": post.DueAt,
	}
	if post.Kind == "event" {
		detail["starts_at"], detail["ends_at"] = post.Schedule.StartsAt, post.Schedule.EndsAt
		detail["starts_on"], detail["ends_on"], detail["timezone"] = post.Schedule.StartsOn, post.Schedule.EndsOn, post.Schedule.Timezone
		if post.Schedule.RollUp != nil {
			detail["roll_up"] = *post.Schedule.RollUp
		}
	}
	if !post.Draft {
		published := post.OccurredAt
		if published.IsZero() {
			published = time.Now().UTC()
		}
		detail["published_at"], detail["published_by"] = published, in.Author
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	rows, err := t.q.InsertGraphBodyPost(ctx, sqlc.InsertGraphBodyPostParams{ID: in.ID, Parent: in.Parent, Author: in.Author, Handle: in.Handle,
		DisplayName: &in.Profile.Name, Tagline: in.Profile.Tagline, Description: in.Profile.Description, Detail: raw, ResponseLimit: post.ResponseLimit, Submission: post.Kind == "form_response"})
	if err != nil {
		return mapErr(err)
	}
	if rows == 0 {
		return domain.ErrForbidden
	}
	if post.BoardFraming != "" {
		if err := t.q.SetPostBoardFraming(ctx, sqlc.SetPostBoardFramingParams{Post: in.ID, Framing: post.BoardFraming}); err != nil {
			return mapErr(err)
		}
	}
	if post.Draft {
		if _, err := t.q.ApplyPostStatus(ctx, sqlc.ApplyPostStatusParams{ID: in.ID, Actor: in.Author, Status: "draft"}); err != nil {
			return mapErr(err)
		}
	}
	return t.referenceCreatedFiles(ctx, in.ID, append(texts(in.Profile.Description), string(post.Settings), string(post.ResponseDefaults))...)
}

func (t *transaction) Graph() app.CreationTx { return &graphCreationTx{t} }

func (t *graphCreationTx) AssignSpacePlans(ctx context.Context, space, author uuid.UUID, plan *uuid.UUID) error {
	return t.q.AssignGraphSpacePlans(ctx, sqlc.AssignGraphSpacePlansParams{Space: space, Author: author, Plan: plan})
}

func (t *graphCreationTx) Mark(ctx context.Context, name string, id uuid.UUID) error {
	return t.q.MarkGraphEntity(ctx, sqlc.MarkGraphEntityParams{Name: name, ID: id})
}

func (t *graphCreationTx) SetCurrentStage(ctx context.Context, space, stage uuid.UUID) error {
	return t.q.SetGraphCurrentStage(ctx, sqlc.SetGraphCurrentStageParams{Space: space, Stage: stage})
}

func (t *graphCreationTx) Room(ctx context.Context, in app.NewEntity, kind string) error {
	detail, err := json.Marshal(map[string]string{"kind": kind})
	if err != nil {
		return err
	}
	if err := t.q.InsertGraphRoom(ctx, sqlc.InsertGraphRoomParams{ID: in.ID, Parent: in.Parent, Author: in.Author, Handle: in.Handle,
		DisplayName: &in.Profile.Name, Tagline: in.Profile.Tagline, Description: in.Profile.Description, Detail: detail}); err != nil {
		return err
	}
	return t.referenceCreatedFiles(ctx, in.ID, texts(in.Profile.Description)...)
}
