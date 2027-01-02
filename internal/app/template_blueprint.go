package app

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type wireDefault struct {
	Owner  string    `json:"owner"`
	Slot   string    `json:"slot"`
	Stage  string    `json:"stage,omitempty"`
	Target uuid.UUID `json:"target"`
}

type templateWire struct {
	profileBlueprint[json.RawMessage]
	Nodes         []map[string]json.RawMessage
	Defaults      []wireDefault
	StageDefaults []wireDefault `json:"stage_defaults"`
	References    []struct {
		Owner, Role string
		Target      struct {
			Local    string
			External uuid.UUID
		}
	}
	Bindings struct {
		Assets    map[string]string
		Documents map[string]json.RawMessage
	}
	AssetManifest map[string]json.RawMessage `json:"assets"`
	envelope      map[string]json.RawMessage
}

func readTemplateWire(ctx context.Context, repo PostCreationRepository, raw json.RawMessage, rootType string) (templateWire, json.RawMessage, error) {
	var wire templateWire
	if json.Unmarshal(raw, &wire) != nil || len(wire.Nodes) == 0 || rawString(wire.Nodes[0]["type"]) != rootType || len(wire.Bindings.Documents) != 0 {
		return wire, nil, invalidCarrier("template blueprint root or bindings", domain.ErrInvalid)
	}
	for _, node := range wire.Nodes {
		if rawString(node["type"]) == "space" {
			var data map[string]json.RawMessage
			if json.Unmarshal(node["data"], &data) != nil || data == nil || data["kind"] != nil {
				return wire, nil, invalidCarrier("space body data", domain.ErrInvalid)
			}
			data["kind"] = json.RawMessage(`"space"`) // discriminator needed only by the existing planner
			node["data"], _ = json.Marshal(data)
		}
	}
	_ = json.Unmarshal(raw, &wire.envelope)
	delete(wire.envelope, "stage_defaults") // bound against the stages minted by the Space writer
	wire.envelope["nodes"], _ = json.Marshal(wire.Nodes)
	expanded, _ := json.Marshal(wire.envelope)
	expanded, err := resolveBlueprintLinkRoles(ctx, repo, expanded)
	return wire, expanded, err
}

func (s *TemplateWriteService) writeBlueprintBody(ctx context.Context, tx Transaction, gate VerifiedOperation, in TemplateMetadataUpdate, shape TemplateBodyShape, result *CopyResult, staged map[string]*preparedPostDocumentCopy) error {
	if gate.Operation == "UPDATE" {
		if err := retireTemplateBody(ctx, tx, in.ID); err != nil {
			return err
		}
		if err := tx.TemplateWrites().SetTemplateSource(ctx, in.ID, uuid.Nil); err != nil {
			return err
		}
	}
	repo := tx.PostCreation()
	wire, expanded, err := readTemplateWire(ctx, repo, in.Blueprint, shape.Root)
	if err != nil {
		return err
	}
	plan, err := repo.Plan(ctx, result.Root, CopyModeCopy, gate, expanded)
	if err != nil {
		return err
	}
	if err := validateBlueprintCarriers(ctx, repo.Schemas(), expanded, false, false, nil); err != nil {
		return err
	}
	plan.templateWire, plan.staged = true, staged
	sources := map[uuid.UUID]struct{}{}
	for _, file := range plan.Files {
		sources[file.SourceFile] = struct{}{}
	}
	readable, err := tx.Documents().ReadableFileSources(ctx, slices.Collect(maps.Keys(sources)))
	if err != nil {
		return err
	}
	if len(readable) != len(sources) {
		return domain.ErrNotFound
	}
	// Link roles in the typed plan are UUIDs. The owning writer has their original names.
	wire.envelope["references"] = json.RawMessage("[]")
	return s.materializeTemplateWire(ctx, tx, wire, plan, result)
}

func (s *TemplateWriteService) materializeTemplateWire(ctx context.Context, tx Transaction, wire templateWire, plan CopyPlan, result *CopyResult) error {
	author := VerdictActor(ctx)
	children := map[uuid.UUID][]int{}
	owners := map[uuid.UUID]AuthorizationEntityType{}
	for i, node := range plan.Nodes {
		children[node.Parent] = append(children[node.Parent], i)
		owners[node.ID] = node.EntityType
	}
	stages := map[string]wiredStage{}
	for i, node := range plan.Nodes {
		switch node.EntityType {
		case "space":
			if err := s.writeWireSpace(ctx, tx, wire, plan, i, children, stages); err != nil {
				return err
			}
		case "post":
			if i == 0 {
				part := wire.part(plan, i, children[node.ID])
				_, err := createPostInTx(ctx, tx, CreatePostInput{Parent: node.Parent, Blueprint: part.Blueprint, templatePlan: &part}, nil,
					&SpaceBodyPostInput{Author: author}, s.Documents)
				if err != nil {
					return err
				}
			} else if owners[node.Parent] != "space" {
				return domain.ErrInvalid
			}
		case "document":
			if owners[node.Parent] != "post" {
				child, err := postDocumentBlueprint(node.Key, maps.Clone(wire.Nodes[i]), wire.AssetManifest, wire.Artifacts, wire.Bindings.Assets)
				if err != nil {
					return err
				}
				_, err = s.Documents.CreateInTx(ctx, tx, CreateDocumentInput{Parent: node.Parent, Role: "standalone",
					DocType: string(node.Kind), Blueprint: child, plannedID: &node.ID, postSnapshot: plan.staged[node.Key]})
				if err != nil {
					return err
				}
			}
		}
	}
	if err := wire.bindLinks(ctx, tx, plan); err != nil {
		return err
	}
	return wire.bindReferences(ctx, tx, plan, stages, result)
}

func (w templateWire) bindLinks(ctx context.Context, tx Transaction, plan CopyPlan) error {
	assets, _, err := postFileSources(postBlueprint{Bindings: struct{ Assets map[string]string }{w.Bindings.Assets}}, tx.FileOrigin())
	if err != nil {
		return err
	}
	links := map[string][]int{}
	for i, link := range w.Links {
		links[link.Owner] = append(links[link.Owner], i)
	}
	for _, node := range plan.Nodes {
		part := w.profileBlueprint
		part.Root, part.Files, part.Links = node.Key, nil, nil
		for _, i := range links[node.Key] {
			part.Links = append(part.Links, w.Links[i])
		}
		if err := part.persistFilesAndLinks(ctx, tx.Graph(), node.ID, assets); err != nil {
			return err
		}
	}
	return nil
}

func (w templateWire) bindReferences(ctx context.Context, tx Transaction, plan CopyPlan, stages map[string]wiredStage, result *CopyResult) error {
	ids := map[string]uuid.UUID{}
	for _, node := range plan.Nodes {
		ids[node.Key] = node.ID
	}
	demands := map[AuthorizationDemand]bool{}
	for _, ref := range w.References {
		if ref.Target.External != uuid.Nil {
			demands[AuthorizationDemand{Target: ref.Target.External, Privilege: "READ"}] = false
		}
	}
	if len(demands) > 0 {
		answers, err := tx.PostCreation().EvaluateAuthorization(ctx, slices.Collect(maps.Keys(demands)), false)
		if err != nil {
			return err
		}
		for _, answer := range answers {
			demands[AuthorizationDemand{Target: answer.Target, Privilege: answer.Privilege}] = answer.Allowed
		}
	}
	refs := make([]NewReference, 0, len(w.References))
	for i, ref := range w.References {
		id := ids[ref.Target.Local]
		if ref.Target.External != uuid.Nil {
			id = ref.Target.External
			if !demands[AuthorizationDemand{Target: id, Privilege: "READ"}] {
				result.Omissions = append(result.Omissions, Omission{Path: fmt.Sprintf("references[%d]", i), Code: "REFERENCE_UNAVAILABLE"})
				continue
			}
		}
		refs = append(refs, NewReference{Owner: ids[ref.Owner], Target: id, Role: ref.Role, SortOrder: int32(i)})
	}
	if err := tx.Graph().InsertReferences(ctx, refs); err != nil {
		return err
	}
	return w.bindDefaults(ctx, tx, ids, stages)
}

type wiredStage struct{ id, owner uuid.UUID }

func (w templateWire) bindDefaults(ctx context.Context, tx Transaction, ids map[string]uuid.UUID, stages map[string]wiredStage) error {
	for _, item := range slices.Concat(w.Defaults, w.StageDefaults) {
		owner := ids[item.Owner]
		var stage *uuid.UUID
		if item.Stage != "" {
			bound := stages[item.Stage]
			if bound.id == uuid.Nil || item.Owner != "" && bound.owner != owner {
				return invalidCarrier("blueprint default stage", domain.ErrInvalid)
			}
			owner, stage, item.Slot = bound.owner, &bound.id, "stage"
		}
		if err := bindTemplateDefault(ctx, tx, owner, item.Slot, stage, &item.Target); err != nil {
			return err
		}
	}
	return nil
}

var templateAssetURI = regexp.MustCompile(`blueprint-asset://[0-9a-f]{64}`)

// The owner writers copy these locators and save the resulting URLs.
func (body postBlueprint) rebindTemplateText(enabled bool) error {
	if !enabled {
		return nil
	}
	var invalid bool
	rebind := func(text string) string {
		return templateAssetURI.ReplaceAllStringFunc(text, func(token string) string {
			uri, bound := body.Bindings.Assets[token[len("blueprint-asset://"):]]
			invalid = invalid || !bound
			return uri
		})
	}
	rebindRaw := func(value *json.RawMessage) {
		if *value != nil {
			*value = json.RawMessage(rebind(string(*value)))
		}
	}
	rebindOptional := func(value **string) {
		if *value != nil {
			*value = new(rebind(**value))
		}
	}
	root := &body.Nodes[0]
	rebindOptional(&root.Profile.Description)
	rebindRaw(&root.Data.Settings)
	rebindRaw(&root.Data.ResponseDefaults)
	for i := range root.Attributes {
		rebindRaw(&root.Attributes[i].Value)
	}
	for i := range body.ChoiceSets {
		set := &body.ChoiceSets[i]
		rebindRaw(&set.Settings)
		for j := range set.Values {
			value := &set.Values[j]
			rebindOptional(&value.Description)
			rebindRaw(&value.Settings)
		}
	}
	for i := range body.Links {
		link := &body.Links[i]
		link.URI = rebind(link.URI)
		rebindOptional(&link.Title)
		rebindOptional(&link.Description)
	}
	if invalid {
		return invalidCarrier("unbound file locator in blueprint text", domain.ErrInvalid)
	}
	return nil
}

func rawString(raw json.RawMessage) string {
	var value string
	_ = json.Unmarshal(raw, &value)
	return value
}

// part gives each existing body writer its document children and owner-local carriers.
func (w templateWire) part(plan CopyPlan, index int, children []int) CopyPlan {
	out, node := maps.Clone(w.envelope), maps.Clone(w.Nodes[index])
	node["parent"] = json.RawMessage("null")
	nodes := make([]map[string]json.RawMessage, 1, 1+len(children))
	nodes[0] = node
	part := plan
	part.Nodes = []CopyPlanNode{plan.Nodes[index]}
	for _, child := range children {
		nodes = append(nodes, w.Nodes[child])
		part.Nodes = append(part.Nodes, plan.Nodes[child])
	}
	out["root"] = node["key"]
	out["nodes"], _ = json.Marshal(nodes)
	for _, field := range []string{"choiceSets", "labels", "files", "links", "defaults"} {
		var rows []map[string]json.RawMessage
		_ = json.Unmarshal(out[field], &rows)
		rows = slices.DeleteFunc(rows, func(row map[string]json.RawMessage) bool { return rawString(row["owner"]) != part.Nodes[0].Key })
		out[field], _ = json.Marshal(rows)
	}
	part.Labels = slices.DeleteFunc(slices.Clone(part.Labels), func(label CopyPlanLabel) bool { return label.Owner != part.Nodes[0].ID })
	part.Blueprint, _ = json.Marshal(out)
	return part
}

type wireSpaceData struct {
	CurrentStage       string `json:"current_stage"`
	ParentRightsPolicy string `json:"parent_rights_policy"`
	Pinned             *bool
	SortOrder          *int32 `json:"sort_order"`
}

func (s *TemplateWriteService) writeWireSpace(ctx context.Context, tx Transaction, w templateWire, plan CopyPlan, i int, children map[uuid.UUID][]int, stages map[string]wiredStage) error {
	node, part := plan.Nodes[i], w.part(plan, i, nil)
	var body postBlueprint
	var data wireSpaceData
	if json.Unmarshal(part.Blueprint, &body) != nil || json.Unmarshal(w.Nodes[i]["data"], &data) != nil {
		return domain.ErrInvalid
	}
	if err := body.rebindTemplateText(true); err != nil {
		return err
	}
	profile := body.Nodes[0].Profile
	if profile.Name == nil || !validCreationTitle(*profile.Name) {
		return invalidCarrier("space profile display name", domain.ErrInvalid)
	}
	space := SpaceBody{Profile: CreationProfile{Name: *profile.Name, Tagline: profile.Tagline, Description: profile.Description},
		Settings: body.Nodes[0].Data.Settings, Facts: map[string]any{"parent_rights_policy": data.ParentRightsPolicy}}
	choices := make(map[string]string)
	body.ChoiceSets = slices.DeleteFunc(body.ChoiceSets, func(set postBlueprintChoiceSet) bool {
		if set.Type != "core.stage" {
			return false
		}
		space.Flow, space.Stages = set.Settings, set.Values
		for _, choice := range set.Values {
			choices[choice.Key] = choice.Value
		}
		return true
	})
	if data.CurrentStage != "" {
		space.CurrentStage = new(choices[data.CurrentStage])
	}
	indexes := make(map[uuid.UUID]int)
	for _, i := range children[node.ID] {
		node := plan.Nodes[i]
		if node.EntityType == "post" {
			var placement struct {
				Stage     string
				SortOrder int32 `json:"sort_order"`
			}
			if err := json.Unmarshal(w.Nodes[i]["data"], &placement); err != nil {
				return invalidCarrier("post placement", err)
			}
			indexes[node.ID] = i
			space.Posts = append(space.Posts, SpaceBodyPost{Source: node.ID, Stage: choices[placement.Stage], SortOrder: placement.SortOrder})
		}
	}
	entity := NewEntity{ID: node.ID, Parent: node.Parent, Author: VerdictActor(ctx), Type: "space", Profile: space.Profile}
	written, err := writeSpaceBody(ctx, tx.Graph(), entity, nil, nil, space, false, nil, func(ctx context.Context, parent, stage uuid.UUID, post SpaceBodyPost) error {
		postPlan := w.part(plan, indexes[post.Source], children[post.Source])
		_, err := createPostInTx(ctx, tx, CreatePostInput{Parent: parent, Stage: &stage, Blueprint: postPlan.Blueprint, templatePlan: &postPlan},
			nil, &SpaceBodyPostInput{Author: entity.Author, Body: post}, s.Documents)
		return err
	})
	if err != nil {
		return err
	}
	for key, name := range choices {
		stages[key] = wiredStage{id: written[name], owner: entity.ID}
	}
	return finishWireSpace(ctx, tx, entity, body, data, part, stages)
}

func finishWireSpace(ctx context.Context, tx Transaction, entity NewEntity, body postBlueprint, data wireSpaceData, part CopyPlan, stages map[string]wiredStage) error {
	if err := tx.Graph().SpaceCopy(ctx, entity.ID, entity.Parent, entity.Profile.Description); err != nil {
		return err
	}
	if data.SortOrder != nil {
		if err := tx.SpaceWrites().SetSortOrders(ctx, []uuid.UUID{entity.ID}, []int32{*data.SortOrder}); err != nil {
			return err
		}
	}
	if data.Pinned != nil {
		if err := tx.SpaceWrites().SetPinned(ctx, entity.ID, *data.Pinned); err != nil {
			return err
		}
	}
	for _, choice := range part.Choices {
		for i := range part.Labels {
			if part.Labels[i].Value == choice.ID && stages[choice.Key].id != uuid.Nil {
				part.Labels[i].Value = stages[choice.Key].id
			}
		}
	}
	return persistPostBody(ctx, tx, entity, part, body)
}
