package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/fileref"
	"github.com/alkem-io/server-go/internal/kind"
)

type TemplateWriteService struct {
	Tx        Transactor
	Snapshot  SnapshotTransactor // createTemplate(source)'s observation
	Documents *DocumentService
}

type ClassificationSet struct {
	ID, Owner uuid.UUID
	Label     string
	Settings  json.RawMessage
	Values    []uuid.UUID
	Selected  []uuid.UUID
}

type TemplateWriteRepository interface {
	BoundAuthorization
	TemplateCreateBody(context.Context, uuid.UUID, AuthorizationEntityKind) (TemplateBodyShape, bool, error)
	CaptureGate(ctx context.Context, scope uuid.UUID, kind AuthorizationEntityKind, source uuid.UUID, refresh bool) (TemplateCapture, error)
	SetTemplateSource(ctx context.Context, id, source uuid.UUID) error
	CaptureStructure(ctx context.Context, entities, spaces []uuid.UUID) ([]CapturedRow, error)
	TemplateUpdateBody(context.Context, uuid.UUID) (TemplateBodyShape, error)
	WireArtifactSources(context.Context, uuid.UUID, []uuid.UUID) (map[uuid.UUID]DocumentContentFile, uuid.UUID, error)
	ReplaceTemplateSection(context.Context, uuid.UUID, uuid.UUID, AttributeInput, []LinkInput) error
	TemplateOwnedChoiceSet(context.Context, uuid.UUID, string) (uuid.UUID, json.RawMessage, error)
	VacateTemplateChoiceValues(context.Context, uuid.UUID, []uuid.UUID) error
	GuidelineSection(context.Context, uuid.UUID) (AttributeInput, error)
	ReplaceGuidelineSection(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, AttributeInput) error
	UpdateTemplateMetadata(context.Context, TemplateMetadataUpdate) error
	TemplateClassification(context.Context, uuid.UUID) (ClassificationSet, error)
	Classification(context.Context, uuid.UUID) (ClassificationSet, error)
	CopyClassification(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string, json.RawMessage) error
	UpdateClassification(context.Context, uuid.UUID, string, json.RawMessage, []uuid.UUID) error
	RemoveClassification(context.Context, uuid.UUID) error
}

func (s *TemplateWriteService) AddClassification(ctx context.Context, target, template uuid.UUID, label *string) (uuid.UUID, error) {
	if label != nil && strings.TrimSpace(*label) == "" {
		return uuid.Nil, fmt.Errorf("classification label is required: %w", domain.ErrInvalid)
	}
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if err := writer(ctx); err != nil {
			return err
		}
		repo := tx.TemplateWrites()
		if err := requireDemands(ctx, repo, target, privilegeUpdate); err != nil {
			return err
		}
		if _, err := tx.SpaceWrites().Subspace(ctx, target); err != nil {
			return err
		}
		if _, err := readTemplateUseState(ctx, tx.TemplateUse(), VerdictActor(ctx), template, "classification"); err != nil {
			return err
		}
		body, err := repo.TemplateClassification(ctx, template)
		if err != nil {
			return err
		}
		name, settings, err := classificationSettings(tx, body.Settings, nil, label, body.Label)
		if err != nil {
			return err
		}
		return repo.CopyClassification(ctx, body.ID, target, ActorFrom(ctx).Effective, name, settings)
	})
	return target, err
}

func (s *TemplateWriteService) UpdateClassification(ctx context.Context, id uuid.UUID, label *string, patch json.RawMessage, selected []uuid.UUID) (uuid.UUID, error) {
	var owner uuid.UUID
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if err := writer(ctx); err != nil {
			return err
		}
		repo := tx.TemplateWrites()
		set, err := repo.Classification(ctx, id)
		if err != nil {
			return err
		}
		owner = set.Owner
		if err := requireDemands(ctx, repo, owner, privilegeUpdate); err != nil {
			return err
		}
		name, settings, err := classificationSettings(tx, set.Settings, patch, label, set.Label)
		if err != nil {
			return err
		}
		values := selected
		if values == nil {
			values = set.Selected
		}
		var limit struct {
			Selection string
			Max       *int
		}
		if err := json.Unmarshal(settings, &limit); err != nil {
			return fmt.Errorf("classification selection settings: %w", domain.ErrInvalid)
		}
		if limit.Selection == "one" && len(values) > 1 || limit.Max != nil && len(values) > *limit.Max {
			return fmt.Errorf("classification selection exceeds its maximum: %w", domain.ErrInvalid)
		}
		if _, duplicate := firstDuplicate(values); duplicate || !choiceSetContains(values, set.Values, func(id uuid.UUID) uuid.UUID { return id }) {
			return fmt.Errorf("classification selection contains a duplicate or foreign choice: %w", domain.ErrInvalid)
		}
		return repo.UpdateClassification(ctx, id, name, settings, values)
	})
	return owner, err
}

func (s *TemplateWriteService) RemoveClassification(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	var owner uuid.UUID
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if err := writer(ctx); err != nil {
			return err
		}
		repo := tx.TemplateWrites()
		set, err := repo.Classification(ctx, id)
		if err != nil {
			return err
		}
		owner = set.Owner
		if err := requireDemands(ctx, repo, owner, privilegeUpdate); err != nil {
			return err
		}
		return repo.RemoveClassification(ctx, id)
	})
	return owner, err
}

// The original label is displayed, the NFC case-folded
// and whitespace-normalized label is the owner-local key. The database unique index
// arbitrates concurrent attempts on that key.
func classificationSettings(tx Transaction, current, patch json.RawMessage, label *string, fallback string) (string, json.RawMessage, error) {
	values := map[string]json.RawMessage{}
	for _, raw := range []json.RawMessage{current, patch} {
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &values); err != nil || values == nil {
				return "", nil, fmt.Errorf("classification settings must be an object: %w", domain.ErrInvalid)
			}
		}
	}
	displayLabel := fallback
	if label == nil {
		if raw := values["display_label"]; raw != nil {
			if err := json.Unmarshal(raw, &displayLabel); err != nil {
				return "", nil, fmt.Errorf("classification display label: %w", domain.ErrInvalid)
			}
		}
	} else {
		displayLabel = *label
	}
	name := norm.NFC.String(cases.Fold().String(norm.NFC.String(strings.Join(strings.Fields(displayLabel), " "))))
	if name == "" {
		return "", nil, fmt.Errorf("classification label is required: %w", domain.ErrInvalid)
	}
	values["display_label"], _ = json.Marshal(displayLabel)
	if string(values["selection"]) == `"one"` && (values["max"] == nil || string(values["max"]) == "null") {
		values["max"] = json.RawMessage("1")
	}
	payload, err := json.Marshal(values)
	if err != nil {
		return "", nil, fmt.Errorf("classification settings: %w", domain.ErrInvalid)
	}
	settings, err := tx.Attributes().Schemas().Normalize("attribute_type_settings", "core/classification", payload)
	if err != nil {
		return "", nil, fmt.Errorf("classification settings: %w: %w", domain.ErrInvalid, err)
	}
	return name, settings, nil
}

type TemplateBodyShape struct{ Root, Section, ChoiceSet string }

type TemplateInit struct {
	Document  *CreateDocumentInput
	Section   *TemplateSectionInit
	ChoiceSet *TemplateChoiceSetInit
}

type TemplateSectionInit struct {
	Value json.RawMessage
	Links []LinkInput
}

type TemplateChoiceSetInit struct {
	Settings json.RawMessage
	Values   []ChoiceInput
}

func (s *TemplateWriteService) CreateTemplate(ctx context.Context, scope uuid.UUID, kind AuthorizationEntityKind, handle *string, in TemplateMetadataUpdate) (*CopyResult, error) {
	author := ActorFrom(ctx).Effective
	if err := writer(ctx); err != nil {
		return nil, err
	}
	profile := templateProfile(in)
	if err := validCreation(scope, author, profile); err != nil {
		return nil, err
	}
	id := uuid.Must(uuid.NewV7())
	in.ID = id
	gate := VerifiedOperation{Operation: "CREATE", Resource: scope}
	staged, err := s.prepareWireArtifacts(ctx, gate, kind, in)
	if err != nil {
		return nil, err
	}
	snapshot, err := s.prepareTemplateDocumentCopy(ctx, scope, kind, in)
	if err != nil {
		return nil, err
	}
	var result *CopyResult
	err = s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		result = &CopyResult{Root: id}
		shape, err := admitTemplateCreation(ctx, tx, scope, kind, in)
		if err != nil {
			return err
		}
		if err := tx.Graph().Template(ctx, NewEntity{ID: id, Parent: scope, Author: author, Type: "template",
			Handle: handle, Profile: profile}, string(kind), json.RawMessage(cmp.Or(string(in.Settings), "{}"))); err != nil {
			return err
		}
		switch {
		case in.Blueprint != nil:
			err = s.writeBlueprintBody(ctx, tx, gate, in, shape, result, staged)
		case in.Init.Document != nil:
			doc := *in.Init.Document
			doc.Parent, doc.DisplayName = id, cmp.Or(doc.DisplayName, &profile.Name)
			doc.postSnapshot = snapshot
			_, err = s.Documents.CreateInTx(ctx, tx, doc)
			if snapshot != nil {
				recordFileOmissions(result, snapshot.removed)
			}
		case in.Init.Section != nil:
			err = writeTemplateSection(ctx, tx, in, shape.Section, false)
		default:
			var plan templateChoicePlan
			plan, err = planTemplateChoices(ctx, tx, id, shape.ChoiceSet, in.Init.ChoiceSet, profile.Name)
			if err == nil {
				err = applyTemplateChoices(ctx, tx, id, plan)
			}
		}
		if err != nil {
			return err
		}
		if err := writeCreatedTemplateMetadata(ctx, tx, in); err != nil {
			return err
		}
		return EntityChanged(ctx, tx, id)
	})
	return result, err
}

func templateProfile(in TemplateMetadataUpdate) (profile CreationProfile) {
	if in.Profile != nil && in.Profile.DisplayName != nil {
		profile = CreationProfile{Name: *in.Profile.DisplayName, Tagline: in.Profile.Tagline, Description: in.Profile.Description}
	}
	return profile
}

// writeCreatedTemplateMetadata writes a new template's location and facets; Graph.Template already wrote its profile and
// re-homed its description.
func writeCreatedTemplateMetadata(ctx context.Context, tx Transaction, in TemplateMetadataUpdate) error {
	if in.Profile.Location == nil && len(in.Facets) == 0 {
		return nil
	}
	in.Profile = &ProfilePatch{Location: in.Profile.Location}
	return writeTemplateMetadata(ctx, tx, in, false)
}

func validateTemplateInit(shape TemplateBodyShape, input *TemplateInit, creating bool) error {
	switch {
	case input == nil:
		return fmt.Errorf("template body is required: %w", domain.ErrInvalid)
	case input.Document != nil:
		if creating && shape.Root == "document" && input.Section == nil && input.ChoiceSet == nil {
			return nil
		}
		return invalidCarrier("template document init does not match the body", domain.ErrInvalid)
	case cmp.Or(shape.Section, shape.ChoiceSet) == "":
		if creating {
			return fmt.Errorf("this template kind needs a structural body: %w", domain.ErrUnavailable)
		}
		return invalidCarrier("template init must match its declared body", domain.ErrInvalid)
	case input.Section != nil && input.ChoiceSet == nil && shape.Section != "":
		return nil
	case input.Section == nil && input.ChoiceSet != nil && shape.ChoiceSet != "":
		return validateTemplateChoiceValues(input.ChoiceSet.Values)
	default:
		return fmt.Errorf("template init must have one member matching its declared body: %w", domain.ErrInvalid)
	}
}

func validateTemplateChoiceValues(choices []ChoiceInput) error {
	// Legacy template.service.ts:271–287 and :541–560 require 1–50 ordered choices with stable local keys.
	if len(choices) == 0 || len(choices) > 50 {
		return fmt.Errorf("template choice set must have 1–50 values: %w", domain.ErrInvalid)
	}
	keys, names := map[string]bool{}, map[string]bool{}
	for _, choice := range choices {
		key, value := strings.TrimSpace(choice.Key), strings.TrimSpace(choice.Value)
		switch {
		case key == "", utf8.RuneCountInString(key) > 128, value == "", strings.ContainsRune(value, 1), keys[key], names[value]:
			return fmt.Errorf("template choice keys and values must be nonempty and unique: %w", domain.ErrInvalid)
		}
		keys[key], names[value] = true, true
	}
	return nil
}

func writeTemplateSection(ctx context.Context, tx Transaction, in TemplateMetadataUpdate, qualified string, updating bool) error {
	namespace, attribute, _ := strings.Cut(qualified, ".")
	if slices.ContainsFunc(in.Facets, func(input AttributeInput) bool {
		return input.Namespace == namespace && input.Name == attribute
	}) {
		return fmt.Errorf("template section was supplied twice: %w", domain.ErrInvalid)
	}
	input := in.Init.Section
	// A section is legacy text or a structured editor value. Its declaration checks the specific shape.
	value := bytes.TrimSpace(input.Value)
	if !json.Valid(value) || value[0] != '"' && value[0] != '{' {
		return fmt.Errorf("template section must be text or an object: %w", domain.ErrInvalid)
	}
	for _, link := range input.Links {
		address, err := url.ParseRequestURI(link.URI)
		_, managed := fileref.Parse(link.URI, tx.FileOrigin())
		if err != nil || address.Scheme == "" && !managed {
			return fmt.Errorf("template section link needs a URI: %w", domain.ErrInvalid)
		}
	}
	section, err := admitTemplateSection(ctx, tx, in.ID, AttributeInput{Namespace: namespace, Name: attribute, Value: input.Value}, updating)
	if err != nil {
		return err
	}
	return tx.TemplateWrites().ReplaceTemplateSection(ctx, in.ID, ActorFrom(ctx).Effective, section, input.Links)
}

func admitTemplateSection(ctx context.Context, tx Transaction, id uuid.UUID, input AttributeInput, updating bool) (AttributeInput, error) {
	admitted, privileges, err := admitAttributes(ctx, tx.Attributes(), id, []AttributeInput{input})
	if err != nil {
		return input, err
	}
	privileges = slices.DeleteFunc(privileges, func(privilege string) bool { return privilege == privilegeUpdate })
	if updating && len(privileges) != 0 {
		if err := requireDemands(ctx, tx.TemplateWrites(), id, privileges...); err != nil {
			return input, err
		}
	}
	return admitted[0], nil
}

type templateChoicePlan struct {
	set              uuid.UUID
	attribute        string
	settings         json.RawMessage
	edits            []ChoiceWriteValue
	removed, renamed []uuid.UUID
}

func planTemplateChoices(ctx context.Context, tx Transaction, id uuid.UUID, qualified string, input *TemplateChoiceSetInit, fallback string) (templateChoicePlan, error) {
	_, attribute, _ := strings.Cut(qualified, ".")
	set, current, err := tx.TemplateWrites().TemplateOwnedChoiceSet(ctx, id, attribute)
	if err != nil {
		return templateChoicePlan{}, err
	}
	_, settings, err := classificationSettings(tx, current, input.Settings, nil, cmp.Or(fallback, attribute))
	if err != nil {
		return templateChoicePlan{}, err
	}
	type storedChoice struct {
		ChoiceWriteValue
		Properties map[string]json.RawMessage
	}
	existing := map[string]storedChoice{}
	if set != uuid.Nil {
		old, err := tx.Stages().Choices(ctx, set)
		if err != nil {
			return templateChoicePlan{}, err
		}
		for _, choice := range old {
			var properties map[string]json.RawMessage
			if err := json.Unmarshal(choice.Settings, &properties); err != nil {
				return templateChoicePlan{}, err
			}
			var key string
			if err := json.Unmarshal([]byte(cmp.Or(string(properties["key"]), `""`)), &key); err != nil {
				return templateChoicePlan{}, err
			}
			// Imported choices use their existing ID as the local key on first edit.
			existing[cmp.Or(key, choice.ID.String())] = storedChoice{choice, properties}
		}
	}
	plan := templateChoicePlan{set: set, attribute: attribute, settings: settings, edits: make([]ChoiceWriteValue, 0, len(input.Values))}
	for i, value := range input.Values {
		value.Key, value.Value, value.SortOrder = strings.TrimSpace(value.Key), strings.TrimSpace(value.Value), int32(i)
		previous, retained := existing[value.Key]
		delete(existing, value.Key)
		if previous.Properties == nil {
			previous.Properties = make(map[string]json.RawMessage, 1)
		}
		previous.Properties["key"], _ = json.Marshal(value.Key)
		value.Settings, err = json.Marshal(previous.Properties)
		if err != nil {
			return templateChoicePlan{}, err
		}
		if retained && previous.Value != value.Value {
			plan.renamed = append(plan.renamed, previous.ID)
		}
		plan.edits = append(plan.edits, ChoiceWriteValue{ID: previous.ID, ChoiceInput: value})
	}
	for _, choice := range existing {
		plan.removed = append(plan.removed, choice.ID)
	}
	return plan, nil
}

func applyTemplateChoices(ctx context.Context, tx Transaction, id uuid.UUID, plan templateChoicePlan) error {
	if plan.set == uuid.Nil {
		values := make([]ChoiceInput, len(plan.edits))
		for i, edit := range plan.edits {
			values[i] = edit.ChoiceInput
		}
		_, err := tx.Graph().Choices(ctx, id, ActorFrom(ctx).Effective, plan.attribute, plan.settings, values)
		return err
	}
	stages := tx.Stages()
	if err := stages.SaveChoiceSettings(ctx, plan.set, plan.settings); err != nil {
		return err
	}
	if len(plan.removed) > 0 {
		if err := stages.DeleteChoices(ctx, plan.set, plan.removed); err != nil {
			return err
		}
	}
	if len(plan.renamed) > 0 {
		if err := tx.TemplateWrites().VacateTemplateChoiceValues(ctx, plan.set, plan.renamed); err != nil {
			return err
		}
	}
	order := make([]uuid.UUID, len(plan.edits))
	for i, edit := range plan.edits {
		var err error
		if edit.ID == uuid.Nil {
			edit.ID = uuid.Must(uuid.NewV7())
			err = stages.InsertChoice(ctx, plan.set, edit)
		} else {
			err = stages.UpdateChoice(ctx, edit)
		}
		if err != nil {
			return err
		}
		order[i] = edit.ID
	}
	return stages.ReorderChoices(ctx, plan.set, order)
}

type TemplateMetadataUpdate struct {
	ID       uuid.UUID
	Init     *TemplateInit
	Profile  *ProfilePatch
	Facets   []AttributeInput
	Tags     []string
	Settings json.RawMessage

	Blueprint json.RawMessage
}

func admitTemplateCreation(ctx context.Context, tx Transaction, scope uuid.UUID, kind AuthorizationEntityKind, in TemplateMetadataUpdate) (TemplateBodyShape, error) {
	shape, allowed, err := tx.TemplateWrites().TemplateCreateBody(ctx, scope, kind)
	if err != nil {
		return shape, err
	}
	if !allowed {
		return shape, domain.ErrForbidden
	}
	values, err := in.settings()
	if err == nil && shape.Root == "space" && values["level"] == nil {
		err = invalidCarrier("settings.level", domain.ErrInvalid)
	}
	if err != nil || in.Blueprint != nil {
		return shape, err
	}
	return shape, validateTemplateInit(shape, in.Init, true)
}

func (in TemplateMetadataUpdate) settings() (map[string]json.RawMessage, error) {
	if in.Settings == nil {
		return make(map[string]json.RawMessage), nil
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(in.Settings, &settings); err != nil || settings == nil {
		return nil, fmt.Errorf("template settings must be an object: %w", domain.ErrInvalid)
	}
	// Validated before any write: stored default bindings cast settings.level to integer (schema.sql:2827).
	var level *int32
	if raw, found := settings["level"]; found && (json.Unmarshal(raw, &level) != nil || level == nil || *level < 0) {
		return nil, invalidCarrier("settings.level", domain.ErrInvalid)
	}
	return settings, nil
}

// UpdateTemplateMetadata is the catalog-only Save boundary (templates.md §5.2).
func (s *TemplateWriteService) UpdateTemplateMetadata(ctx context.Context, in TemplateMetadataUpdate) (*CopyResult, error) {
	if _, err := in.settings(); err != nil {
		return nil, err
	}
	if err := writer(ctx); err != nil {
		return nil, err
	}
	gate := VerifiedOperation{Operation: "UPDATE", Resource: in.ID}
	staged, err := s.prepareWireArtifacts(ctx, gate, "", in)
	if err != nil {
		return nil, err
	}
	var result *CopyResult
	err = s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		result = &CopyResult{Root: in.ID}
		if err := writeTemplateMetadata(ctx, tx, in, true); err != nil {
			return err
		}
		profile := cmp.Or(in.Profile, &ProfilePatch{})
		if in.Tags != nil || cmp.Or(profile.DisplayName, profile.Description) != nil {
			if err := EntityChanged(ctx, tx, in.ID); err != nil {
				return err
			}
		}
		return s.updateTemplateBody(ctx, tx, gate, in, result, staged)
	})
	return result, err
}

// updateTemplateBody applies any body change using the metadata write's transaction.
func (s *TemplateWriteService) updateTemplateBody(ctx context.Context, tx Transaction, gate VerifiedOperation, in TemplateMetadataUpdate, result *CopyResult, staged map[string]*preparedPostDocumentCopy) error {
	if in.Init == nil && in.Blueprint == nil {
		return nil
	}
	shape, err := tx.TemplateWrites().TemplateUpdateBody(ctx, in.ID)
	if err != nil {
		return err
	}
	if in.Blueprint != nil {
		return s.writeBlueprintBody(ctx, tx, gate, in, shape, result, staged)
	}
	if err := validateTemplateInit(shape, in.Init, false); err != nil {
		return err
	}
	if in.Init.Section != nil {
		return writeTemplateSection(ctx, tx, in, shape.Section, true)
	}
	plan, err := planTemplateChoices(ctx, tx, in.ID, shape.ChoiceSet, in.Init.ChoiceSet, "")
	if err != nil {
		return err
	}
	return applyTemplateChoices(ctx, tx, in.ID, plan)
}

func writeTemplateMetadata(ctx context.Context, tx Transaction, in TemplateMetadataUpdate, updating bool) error {
	admitted, declared, err := admitAttributes(ctx, tx.Attributes(), in.ID, in.Facets)
	if err != nil {
		return err
	}
	repo := tx.TemplateWrites()
	if updating {
		if err := requireDemands(ctx, repo, in.ID, append([]string{privilegeUpdate}, declared...)...); err != nil {
			return err
		}
	}
	if err := repo.UpdateTemplateMetadata(ctx, in); err != nil {
		return err
	}
	return tx.Attributes().WriteAttributes(ctx, in.ID, ActorFrom(ctx).Effective, admitted)
}

type ClearedTemplateDefault struct {
	Template, Scope uuid.UUID
	Slot            string
	Stage           *uuid.UUID
}

type clearedTemplateBindings struct {
	Template uuid.UUID   `json:"template_id"`
	Slots    []string    `json:"cleared_slots"`
	Stages   []uuid.UUID `json:"cleared_stage_ids"`
}

func retireTemplateDefaults(ctx context.Context, tx CreationTx, tree []PostRetirementNode) error {
	var templates []uuid.UUID
	for _, node := range tree {
		if node.Type == "template" {
			templates = append(templates, node.ID)
		}
	}
	if len(templates) == 0 {
		return nil
	}
	rows, err := tx.ClearTemplateDefaults(ctx, templates)
	if err != nil {
		return err
	}
	var facts []kind.OutboxEvent
	for i := 0; i < len(rows); {
		template, scope := rows[i].Template, rows[i].Scope
		bindings := clearedTemplateBindings{Template: template, Slots: []string{}, Stages: []uuid.UUID{}}
		for i < len(rows) && rows[i].Template == template && rows[i].Scope == scope {
			if row := rows[i]; row.Stage == nil {
				bindings.Slots = append(bindings.Slots, row.Slot)
			} else {
				bindings.Stages = append(bindings.Stages, *row.Stage)
			}
			i++
		}
		event, err := auditTemplateDefaultsClear(ctx, tx, scope, bindings)
		if err != nil {
			return err
		}
		facts = append(facts, event)
	}
	return tx.Enqueue(ctx, facts)
}

func auditTemplateDefaultsClear(ctx context.Context, tx CreationTx, scope uuid.UUID, bindings clearedTemplateBindings) (kind.OutboxEvent, error) {
	actor := ActorFrom(ctx)
	attribution := map[string]uuid.UUID{"effective": actor.Effective}
	if actor.Requester != actor.Effective {
		attribution["initiator"] = actor.Requester
	}
	payload, _ := json.Marshal(struct {
		clearedTemplateBindings
		Refs        map[string][]uuid.UUID `json:"refs"`
		Attribution map[string]uuid.UUID   `json:"attribution"`
	}{bindings, map[string][]uuid.UUID{
		"actors": knownActors([]uuid.UUID{AttributedActor(ctx), actor.Effective, actor.Requester}), "subjects": {scope, bindings.Template},
	}, attribution})
	const action = "template_defaults_cleared"
	err := tx.Audit().Append(ctx, &audit.Write{Category: "platform_configuration", Action: action, SubjectID: &scope,
		Outcome: audit.OutcomeConfigurationChanged, Payload: payload})
	return kind.OutboxEvent{Kind: "template.defaults_cleared.v1", AggregateID: scope, Payload: payload}, err
}
