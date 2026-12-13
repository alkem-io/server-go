package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/fileref"
)

func (s *Store) ReadTemplateFaces(ctx context.Context, ids []uuid.UUID, selection app.TemplateFaceSelection) (map[uuid.UUID]*app.TemplateFace, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (map[uuid.UUID]*app.TemplateFace, error) {
		rows, err := bound.q.ReadTemplateFaces(ctx, sqlc.ReadTemplateFacesParams{
			Ids: ids, ReadReady: selection.Ready, ReadBody: selection.Body, ReadPrivileges: selection.Privileges,
		})
		if err != nil {
			return nil, fmt.Errorf("template faces: %w", mapErr(err))
		}
		faces := make(map[uuid.UUID]*app.TemplateFace, len(rows))
		for _, row := range rows {
			slices.Sort(row.Privileges)
			faces[row.ID] = &app.TemplateFace{Settings: json.RawMessage(row.Settings), Ready: row.Ready, BodyID: row.BodyID, Privileges: row.Privileges}
		}
		return faces, nil
	})
}

func (s *Store) ReadStageDefaultTargets(ctx context.Context, stages []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (map[uuid.UUID]uuid.UUID, error) {
		rows, err := bound.q.ReadStageDefaultTargets(ctx, stages)
		if err != nil {
			return nil, fmt.Errorf("stage default targets: %w", mapErr(err))
		}
		bindings := make(map[uuid.UUID]uuid.UUID, len(rows))
		for _, row := range rows {
			bindings[row.StageID] = row.TemplateID
		}
		return bindings, nil
	})
}

type templateWrites struct{ *transaction }

func (t *transaction) TemplateWrites() app.TemplateWriteRepository { return templateWrites{t} }

func (r templateWrites) TemplateCreateBody(ctx context.Context, scope uuid.UUID, kind app.AuthorizationEntityKind) (app.TemplateBodyShape, bool, error) {
	row, err := r.q.TemplateCreateBody(ctx, sqlc.TemplateCreateBodyParams{Scope: scope, Kind: sqlc.AuthzEntityKind(kind)})
	return app.TemplateBodyShape{Root: row.RootType, Section: row.SectionName, ChoiceSet: row.ChoiceSetName}, row.Allowed, mapErr(err)
}

// CaptureGate is createTemplate(source)'s one gate statement.
func (r templateWrites) CaptureGate(ctx context.Context, scope uuid.UUID, kind app.AuthorizationEntityKind, source uuid.UUID, refresh bool) (app.TemplateCapture, error) {
	var inputKind *string
	if !refresh {
		inputKind = new(string(kind))
	}
	row, err := r.q.TemplateCaptureGate(ctx, sqlc.TemplateCaptureGateParams{Scope: scope, Kind: inputKind, Source: source, Refresh: refresh})
	return app.TemplateCapture{Kind: row.Kind, SourceType: row.SourceType, SourceParent: row.SourceParent, Source: row.SourceBody,
		Allowed: row.Allowed, Level: row.Level, Bucket: row.Bucket, Catalogue: row.CatalogueCopy, Ready: row.Ready}, mapErr(err)
}

func (r templateWrites) CaptureStructure(ctx context.Context, entities, spaces []uuid.UUID) ([]app.CapturedRow, error) {
	rows, err := r.q.CaptureStructure(ctx, sqlc.CaptureStructureParams{Entities: entities, Spaces: spaces})
	structure := make([]app.CapturedRow, len(rows))
	for i, row := range rows {
		structure[i] = app.CapturedRow(row)
	}
	return structure, mapErr(err)
}

func (r templateWrites) SetTemplateSource(ctx context.Context, id, source uuid.UUID) error {
	return mapErr(r.q.SetTemplateSource(ctx, sqlc.SetTemplateSourceParams{ID: id, Source: source}))
}

func (r templateWrites) TemplateUpdateBody(ctx context.Context, id uuid.UUID) (app.TemplateBodyShape, error) {
	row, err := r.q.TemplateUpdateBody(ctx, id)
	return app.TemplateBodyShape{Root: row.RootType, Section: row.SectionName, ChoiceSet: row.ChoiceSetName}, mapErr(err)
}

func (r templateWrites) TemplateOwnedChoiceSet(ctx context.Context, owner uuid.UUID, name string) (uuid.UUID, json.RawMessage, error) {
	row, err := r.q.TemplateOwnedChoiceSet(ctx, sqlc.TemplateOwnedChoiceSetParams{Owner: owner, Attribute: name})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil, nil
	}
	return row.ID, row.Settings, mapErr(err)
}

func (r templateWrites) VacateTemplateChoiceValues(ctx context.Context, set uuid.UUID, ids []uuid.UUID) error {
	return mapErr(r.q.VacateTemplateChoiceValues(ctx, sqlc.VacateTemplateChoiceValuesParams{Owner: set, Ids: ids}))
}

func (r templateWrites) TemplateClassification(ctx context.Context, template uuid.UUID) (app.ClassificationSet, error) {
	rows, err := r.q.TemplateBodyClassification(ctx, template)
	if err != nil {
		return app.ClassificationSet{}, mapErr(err)
	}
	if len(rows) != 1 {
		return app.ClassificationSet{}, app.ErrTemplateNotReady
	}
	return app.ClassificationSet{ID: rows[0].ID, Owner: template, Label: rows[0].DisplayName, Settings: rows[0].Settings}, nil
}

func (r templateWrites) Classification(ctx context.Context, id uuid.UUID) (app.ClassificationSet, error) {
	row, err := r.q.FindSpaceClassification(ctx, id)
	if err != nil {
		return app.ClassificationSet{}, mapErr(err)
	}
	values, err := r.q.FindClassificationValues(ctx, id)
	if err != nil {
		return app.ClassificationSet{}, mapErr(err)
	}
	set := app.ClassificationSet{ID: id, Owner: row.Owner, Label: row.Name, Settings: row.Settings}
	for _, value := range values {
		set.Values = append(set.Values, value.ID)
		if value.Selected {
			set.Selected = append(set.Selected, value.ID)
		}
	}
	return set, nil
}

func (r templateWrites) CopyClassification(ctx context.Context, source, target, author uuid.UUID, name string, settings json.RawMessage) error {
	values, err := (stageWrites{r.BoundStore}).Choices(ctx, source)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(append([]app.ChoiceWriteValue{}, values...))
	if err != nil {
		return err
	}
	owned, err := ownTexts(fileref.AsCopy(ctx), r.BoundStore, target, settings, json.RawMessage(raw))
	if err != nil {
		return err
	}
	rows, err := r.q.CopySpaceClassification(ctx, sqlc.CopySpaceClassificationParams{
		Source: source, Owner: target, Author: author, Name: name, Settings: owned[0], Choices: owned[1],
	})
	return classificationWriteResult(rows, err)
}

func (r templateWrites) UpdateClassification(ctx context.Context, id uuid.UUID, name string, settings json.RawMessage, values []uuid.UUID) error {
	_, _, settings, err := (stageWrites{r.BoundStore}).admitChoiceText(ctx, r.q.ChoiceSetOwner, id, nil, nil, settings)
	if err != nil {
		return err
	}
	if values == nil {
		values = []uuid.UUID{}
	}
	rows, err := r.q.UpdateSpaceClassification(ctx, sqlc.UpdateSpaceClassificationParams{
		ID: id, Name: name, Settings: settings, Selected: values,
	})
	return classificationWriteResult(rows, err)
}

func (r templateWrites) RemoveClassification(ctx context.Context, id uuid.UUID) error {
	rows, err := r.q.RemoveSpaceClassification(ctx, id)
	return classificationWriteResult(rows, err)
}

func classificationWriteResult(rows int64, err error) error {
	if err != nil {
		return mapErr(err)
	}
	if rows != 1 {
		return domain.ErrNotFound
	}
	return nil
}

func (r templateWrites) UpdateTemplateMetadata(ctx context.Context, in app.TemplateMetadataUpdate) error {
	owned, err := ownTexts(ctx, r.BoundStore, in.ID, in.Settings)
	if err != nil {
		return err
	}
	n, err := r.q.UpdateTemplateMetadata(ctx, sqlc.UpdateTemplateMetadataParams{ID: in.ID, Settings: owned[0]})
	if err != nil {
		return mapErr(err)
	}
	if n != 1 {
		return domain.ErrNotFound
	}
	if err := patchProfile(ctx, r.BoundStore, in.ID, in.Profile); err != nil {
		return err
	}
	return replaceTags(ctx, r.db, in.ID, in.Tags)
}

func (r templateWrites) GuidelineSection(ctx context.Context, id uuid.UUID) (app.AttributeInput, error) {
	row, err := r.q.GuidelineTemplateSection(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.AttributeInput{}, app.ErrTemplateNotReady
	}
	return app.AttributeInput{Namespace: row.Namespace, Name: row.Name, Value: row.Value}, mapErr(err)
}

func (r templateWrites) ReplaceGuidelineSection(ctx context.Context, target, source, author uuid.UUID, section app.AttributeInput) error {
	return r.replaceTemplateSection(ctx, target, author, section, source, nil)
}

func (r templateWrites) ReplaceTemplateSection(ctx context.Context, target, author uuid.UUID, section app.AttributeInput, input []app.LinkInput) error {
	var links []sqlc.ReadTemplateLinksRow
	if len(input) > 0 {
		role, err := r.q.WritableLinkRole(ctx, sqlc.WritableLinkRoleParams{Owner: target, Role: section.Name})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("template section has no declared link role: %w", domain.ErrInvalid)
		}
		if err != nil {
			return mapErr(err)
		}
		links = make([]sqlc.ReadTemplateLinksRow, len(input))
		for i, link := range input {
			links[i] = sqlc.ReadTemplateLinksRow{Role: role, Uri: link.URI, Title: link.Title,
				Description: link.Description, FileID: link.File, SortOrder: int32(i)}
		}
	}
	return r.replaceTemplateSection(ctx, target, author, section, uuid.Nil, links)
}

func (r templateWrites) replaceTemplateSection(ctx context.Context, target, author uuid.UUID, section app.AttributeInput, source uuid.UUID, links []sqlc.ReadTemplateLinksRow) error {
	before, err := r.q.ClearTemplateSectionLinks(ctx, sqlc.ClearTemplateSectionLinksParams{Owner: target, RoleName: section.Name})
	if err != nil {
		return mapErr(err)
	}
	if source != uuid.Nil { // the source template's stored links of the section's role
		if links, err = r.q.ReadTemplateLinks(ctx, sqlc.ReadTemplateLinksParams{Owner: source, RoleName: &section.Name}); err != nil {
			return mapErr(err)
		}
	}
	copier := &postCreationRepository{t: r.transaction}
	rewrite, err := copier.copyTemplateLinkRows(ctx, target, author, links, string(section.Value))
	if err != nil {
		return err
	}
	section.Value = json.RawMessage(rewrite(string(section.Value)))
	if err := r.writeAttributes(ctx, target, author, []app.AttributeInput{section}); err != nil {
		return err
	}
	released := make([]uuid.UUID, 0, len(before))
	for _, id := range before {
		if id != nil {
			released = append(released, *id)
		}
	}
	return r.releaseOwnerFiles(ctx, target, released...)
}

func (r templateWrites) WireArtifactSources(ctx context.Context, scope uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]app.DocumentContentFile, uuid.UUID, error) {
	rows, err := r.q.WireArtifactSources(ctx, sqlc.WireArtifactSourcesParams{Scope: scope, Files: ids})
	files := make(map[uuid.UUID]app.DocumentContentFile, len(rows))
	var bucket uuid.UUID
	for _, row := range rows {
		bucket = row.Bucket
		files[row.ID] = app.DocumentContentFile{ID: row.ID, Hash: row.ContentHash, Size: row.Size, MIME: row.Mime, Name: row.Name, Metadata: row.ContentMetadata}
	}
	return files, bucket, mapErr(err)
}
