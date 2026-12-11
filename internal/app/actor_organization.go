package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/mail"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type OrganizationDetails struct {
	LegalName    *string `json:"legal_name"`
	Domain       *string `json:"domain"`
	Website      *string `json:"website"`
	ContactEmail *string `json:"contact_email"`
}

type profileBlueprint[Details any] struct {
	V     int
	Root  string
	Nodes []struct {
		creationNode
		Parent  *string
		Data    Details `json:"data"`
		Profile struct {
			DisplayName          string `json:"display_name"`
			Tagline, Description *string
			Location             json.RawMessage
		}
	}
	Labels []struct {
		Owner, Type, Name string
		Value             string `json:"value_text"`
		Order             int    `json:"sort_order"`
	}
	Links []struct {
		Owner, Role, URI, Asset string
		Title, Description      *string
		Order                   int `json:"sort_order"`
	}
	References []struct {
		Owner, Role string
		Target      struct{ External uuid.UUID }
		Order       int `json:"sort_order"`
	}
	Files []struct {
		Owner string
		PostBlueprintFile
	}
	Assets map[string]struct {
		Digest string
		Size   int64
	}
	Bindings             struct{ Assets map[string]string }
	ChoiceSets, Defaults []json.RawMessage
	Artifacts            map[string]json.RawMessage
	StageDefaults        []json.RawMessage `json:"stage_defaults"`
}

func (b *profileBlueprint[Details]) decode(raw json.RawMessage, kind AuthorizationEntityType) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(b); err != nil || b.V != 1 || len(b.Nodes) != 1 {
		return domain.ErrInvalid
	}
	root := b.Nodes[0]
	if root.Key == "" || root.Key != b.Root || root.Type != string(kind) || root.Parent != nil ||
		len(root.Attributes)+len(b.ChoiceSets)+len(b.Defaults)+len(b.StageDefaults)+len(b.Artifacts) != 0 {
		return domain.ErrInvalid
	}
	return nil
}

type organizationBlueprint struct {
	profileBlueprint[OrganizationDetails]
}

func (b *organizationBlueprint) decode(raw json.RawMessage) error {
	if err := b.profileBlueprint.decode(raw, "organization"); err != nil {
		return err
	}
	root := b.Nodes[0]
	for _, detail := range []*string{root.Data.LegalName, root.Data.Domain, root.Data.Website, root.Data.ContactEmail} {
		if detail != nil && utf8.RuneCountInString(*detail) > 128 {
			return domain.ErrInvalid
		}
	}
	if email := root.Data.ContactEmail; email != nil {
		if address, err := mail.ParseAddress(*email); err != nil || address.Address != *email {
			return domain.ErrInvalid
		}
	}
	return nil
}

func (s Creation) CreateOrganizationIntent(ctx context.Context, raw json.RawMessage, handle *string) (*CopyResult, error) {
	var blueprint organizationBlueprint
	if err := blueprint.decode(raw); err != nil {
		return nil, err
	}
	actor := VerdictActor(ctx)
	profile := blueprint.profile()
	if err := validCreation(entity.PlatformID, actor, profile); err != nil {
		return nil, err
	}
	if handle != nil && *handle == "" {
		handle = nil
	}
	id, account := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	node := NewEntity{id, entity.PlatformID, actor, "organization", handle, profile}
	omissions, err := blueprint.omissions()
	if err != nil {
		return nil, err
	}
	err = s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		if err := blueprint.write(ctx, tx, node, account); err != nil {
			return err
		}
		return EntityChanged(ctx, tx, id)
	})
	if err != nil {
		return nil, err
	}
	return &CopyResult{Root: id, Omissions: omissions}, nil
}

func (b profileBlueprint[Details]) omissions() ([]Omission, error) {
	omissions := make([]Omission, 0, len(b.References))
	for index, reference := range b.References {
		if reference.Owner != b.Root || reference.Role == "" || reference.Target.External == uuid.Nil {
			return nil, domain.ErrInvalid
		}
		omissions = append(omissions, Omission{Path: fmt.Sprintf("references[%d]", index), Code: "REFERENCE_UNAVAILABLE"})
	}
	return omissions, nil
}

func (b organizationBlueprint) write(ctx context.Context, tx CreationTx, node NewEntity, account uuid.UUID) error {
	allowed, err := tx.Credentials().HasPrivilege(ctx, node.Author, entity.PlatformID, credential.PrivilegeCreateOrganization())
	if err != nil {
		return err
	}
	if !allowed {
		return domain.ErrForbidden
	}
	root := b.Nodes[0]
	assets, err := b.bindAssets(ctx, tx, &node.Profile)
	if err != nil {
		return err
	}
	if err := tx.Organization(ctx, node, account, &root.Data); err != nil {
		return err
	}
	return b.persistProfile(ctx, tx, node.ID, assets)
}

func (b profileBlueprint[Details]) profile() CreationProfile {
	p := b.Nodes[0].Profile
	return CreationProfile{Name: p.DisplayName, Tagline: p.Tagline, Description: p.Description}
}

func (b profileBlueprint[Details]) persistProfile(ctx context.Context, tx CreationTx, id uuid.UUID, assets map[string]uuid.UUID) error {
	if location := b.Nodes[0].Profile.Location; len(location) != 0 {
		if err := tx.PostCreation().Location(ctx, id, location); err != nil {
			return err
		}
	}
	if err := b.persistLabels(ctx, tx, id); err != nil {
		return err
	}
	return b.persistFilesAndLinks(ctx, tx, id, assets)
}

func (b profileBlueprint[Details]) persistLabels(ctx context.Context, tx CreationTx, id uuid.UUID) error {
	labels := make(map[string][]string)
	for _, label := range b.Labels {
		name, declared := strings.CutPrefix(label.Type, "core.")
		if label.Owner != b.Root || !declared || label.Name != "default" || label.Value == "" {
			return domain.ErrInvalid
		}
		labels[name] = append(labels[name], label.Value)
	}
	for name, values := range labels {
		if err := tx.ActorWrites().SetLabels(ctx, SetLabelsInput{Entity: id, Name: &name, Values: values}); err != nil {
			return err
		}
	}
	return nil
}

// Verify each binding once, then use its typed file ID for all profile occurrences.
func (b profileBlueprint[Details]) bindAssets(ctx context.Context, tx CreationTx, profile *CreationProfile) (map[string]uuid.UUID, error) {
	if len(b.Assets) != len(b.Bindings.Assets) {
		return nil, domain.ErrInvalid
	}
	assets := make(map[string]uuid.UUID, len(b.Assets))
	for key, manifest := range b.Assets {
		address, found := strings.CutPrefix(b.Bindings.Assets[key], "/api/files/")
		id, err := uuid.Parse(address)
		if !found || err != nil || manifest.Digest != key || id == uuid.Nil {
			return nil, domain.ErrInvalid
		}
		if err := tx.BlueprintAsset(ctx, id, manifest.Digest, manifest.Size); err != nil {
			return nil, err
		}
		assets[key] = id
		if profile.Description != nil {
			description := strings.ReplaceAll(*profile.Description, "blueprint-asset://"+key, "/api/files/"+id.String())
			profile.Description = &description
		}
	}
	if profile.Description != nil && strings.Contains(*profile.Description, "blueprint-asset://") {
		return nil, domain.ErrInvalid
	}
	return assets, nil
}

func (b profileBlueprint[Details]) persistFilesAndLinks(ctx context.Context, tx CreationTx, id uuid.UUID, assets map[string]uuid.UUID) error {
	links := make([]LinkInput, 0, len(b.Links))
	for index, link := range b.Links {
		if link.Owner != b.Root || link.URI == "" {
			return domain.ErrInvalid
		}
		input := LinkInput{Owner: id, Role: link.Role, URI: link.URI, Title: link.Title, Description: link.Description, SortOrder: &index}
		if link.Asset != "" {
			file, found := assets[link.Asset]
			if !found {
				return domain.ErrInvalid
			}
			input.File = &file
			if input.URI == "blueprint-asset://"+link.Asset {
				input.URI = "/api/files/" + file.String()
			}
		}
		links = append(links, input)
	}
	if err := tx.ActorWrites().UpsertLinks(ctx, id, links...); err != nil {
		return err
	}
	sources, files := make([]uuid.UUID, len(b.Files)), make([]PostBlueprintFile, len(b.Files))
	for index, file := range b.Files {
		id, found := assets[file.Asset]
		if !found || file.Owner != b.Root {
			return domain.ErrInvalid
		}
		order := index
		file.SortOrder = &order
		sources[index], files[index] = id, file.PostBlueprintFile
	}
	return tx.PostCreation().AttachFiles(ctx, id, sources, files, false)
}
