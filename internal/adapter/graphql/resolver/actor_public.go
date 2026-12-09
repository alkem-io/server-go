package resolver

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *Resolver) User() generated.UserResolver { return &userResolver{r} }

type userResolver struct{ *Resolver }

// Directory cards have no detail verdicts; collections remain empty.
func actorPublicFields(header *app.NodeHeader) app.PublicActor {
	if header == nil || header.Details.PublicActor == nil {
		return app.PublicActor{}
	}
	return *header.Details.PublicActor
}

// actorRelations are a face's relation fields; a face whose root read none (a revisit below the listed targets, or a root
// that reads no relations) answers the not-built marker, never an empty list.
func actorRelations(header *app.NodeHeader) (app.PublicActor, error) {
	if header == nil || header.Details.PublicActor == nil {
		return app.PublicActor{}, &app.RemovedReadPathError{Site: "actor-relations", Refusal: domain.ErrUnavailable}
	}
	return *header.Details.PublicActor, nil
}

func (r *userResolver) Organizations(_ context.Context, obj *model.User) ([]model.OrganizationMembership, error) {
	p, err := actorRelations(obj.Header)
	if err != nil {
		return nil, err
	}
	result := make([]model.OrganizationMembership, 0, len(p.Organizations))
	for _, row := range p.Organizations {
		if n := obj.Document.Actor(row.Organization); n != nil && n.FaceVisible() {
			organization, ok := bootActor(n, obj.Document).(*model.Organization)
			if ok {
				result = append(result, model.OrganizationMembership{Organization: organization, Roles: row.Roles})
			}
		}
	}
	return result, nil
}
func (r *userResolver) Memberships(_ context.Context, obj *model.User) ([]model.SpaceMembership, error) {
	if _, err := actorRelations(obj.Header); err != nil {
		return nil, err
	}
	return bootActorMemberships(obj.Header, obj.Document), nil
}

func bootActorMemberships(header *app.NodeHeader, document app.BootDocument) []model.SpaceMembership {
	rows := actorPublicFields(header).Memberships
	result := make([]model.SpaceMembership, 0, len(rows))
	for _, row := range rows {
		if n := document[row.Space]; n != nil && n.FaceVisible() {
			result = append(result, model.SpaceMembership{Space: bootSpace(n, document), Roles: row.Roles, JoinedAt: row.JoinedAt})
		}
	}
	return result
}

func (r *userResolver) Hosted(_ context.Context, obj *model.User) (*model.HostedResources, error) {
	p := actorPublicFields(obj.Header)
	return bootHosted(p.Hosted, obj.Document), nil
}
func (r *Resolver) Organization() generated.OrganizationResolver { return &organizationResolver{r} }

type organizationResolver struct{ *Resolver }

func (r *organizationResolver) Verification(_ context.Context, obj *model.Organization) (*model.VerificationState, error) {
	if obj.Verification != nil && !obj.Verification.IsValid() {
		return nil, domain.ErrUnavailable
	}
	return obj.Verification, nil
}

func (r *organizationResolver) AssociateCount(_ context.Context, obj *model.Organization) (*int, error) {
	p, err := actorRelations(obj.Header)
	return p.AssociateCount, err
}
func (r *organizationResolver) Associates(_ context.Context, obj *model.Organization) ([]model.User, error) {
	p, err := actorRelations(obj.Header)
	return organizationUsers(p.Associates, obj.Document), err
}
func (r *organizationResolver) Admins(_ context.Context, obj *model.Organization) ([]model.User, error) {
	p, err := actorRelations(obj.Header)
	return organizationUsers(p.Admins, obj.Document), err
}
func (r *organizationResolver) Owners(_ context.Context, obj *model.Organization) ([]model.User, error) {
	p, err := actorRelations(obj.Header)
	return organizationUsers(p.Owners, obj.Document), err
}

func organizationUsers(ids []uuid.UUID, document app.BootDocument) []model.User {
	if ids == nil {
		return nil
	}
	result := make([]model.User, 0, len(ids))
	for _, id := range ids {
		if n := document.Actor(id); n != nil && n.Has("READ") {
			user, ok := bootActor(n, document).(*model.User)
			if ok {
				result = append(result, *user)
			}
		}
	}
	return result
}
func (r *organizationResolver) SpacesLed(_ context.Context, obj *model.Organization) ([]model.Space, error) {
	p, err := actorRelations(obj.Header)
	return bootSpaceFaces(p.SpacesLed, obj.Document), err
}
func (r *organizationResolver) SpacesMemberOf(_ context.Context, obj *model.Organization) ([]model.Space, error) {
	p, err := actorRelations(obj.Header)
	return bootSpaceFaces(p.SpacesMemberOf, obj.Document), err
}
func (r *organizationResolver) Hosted(_ context.Context, obj *model.Organization) (*model.HostedResources, error) {
	p := actorPublicFields(obj.Header)
	return bootHosted(p.Hosted, obj.Document), nil
}

// Each source SQL filters its collection tier; mapping preserves the canonical metadata face.
func bootSpaceFaces(ids []uuid.UUID, document app.BootDocument) []model.Space {
	result := make([]model.Space, 0, len(ids))
	for _, id := range ids {
		if n := document[id]; n != nil && n.FaceVisible() {
			result = append(result, *bootSpace(n, document))
		}
	}
	return result
}
func bootHosted(h *app.ViewerHosted, document app.BootDocument) *model.HostedResources {
	if h == nil {
		return nil
	}
	result := &model.HostedResources{
		Spaces: bootSpaceFaces(h.Spaces, document), Agents: []model.Agent{},
		Packs: make([]model.InnovationPack, 0, len(h.Packs)), Homepages: make([]model.InnovationHub, 0, len(h.Homepages)),
	}
	for _, id := range h.Packs {
		if n := document[id]; n != nil && n.FaceVisible() {
			result.Packs = append(result.Packs, *bootPack(n, document))
		}
	}
	for _, id := range h.Homepages {
		if n := document[id]; n != nil && n.FaceVisible() {
			result.Homepages = append(result.Homepages, *bootHub(n, document))
		}
	}
	if h.Agents != nil {
		result.Agents = make([]model.Agent, 0, len(h.Agents))
		for _, id := range h.Agents {
			if n := document.Actor(id); n != nil && n.Has("READ") {
				agent, ok := bootActor(n, document).(*model.Agent)
				if ok {
					result.Agents = append(result.Agents, *agent)
				}
			}
		}
	}
	return result
}
func bootAgent(n *app.NodeHeader, address *string, document app.BootDocument) *model.Agent {
	settings, prefs := bootActorPreferences(n)
	result := &model.Agent{EntityType: n.Type, ID: n.ID, Handle: *n.Handle, ActorType: n.Type, URL: address, About: bootAbout(n), Can: bootActorCan(n), Header: n, Document: document, Keywords: []string{}, Links: []model.Link{}, Settings: settings, NotificationPrefs: prefs}
	if n.Kind != nil {
		result.Kind = model.AgentKind(strings.ToUpper(*n.Kind))
	}
	if a := n.Details.Actor; a != nil {
		if n.CanReadField("keywords") {
			result.Keywords = orEmpty(a.Keywords)
		}
		if n.CanReadField("links") {
			result.Links = bootLinks(a.Links)
		}
	}
	if n.Details.PublicActor == nil || n.Details.PublicActor.Agent == nil {
		return result
	}
	a := n.Details.PublicActor.Agent
	if a.Kind != nil {
		kind := model.AgentKind(strings.ToUpper(*a.Kind))
		result.Kind = kind
	}
	result.KnowledgeDescription, result.KnowledgeKind = a.KnowledgeDescription, a.KnowledgeKind
	if a.Knowledge != nil {
		if target := document[*a.Knowledge]; target != nil && target.Type == "space" && target.FaceVisible() {
			result.Knowledge = bootSpace(target, document)
		}
	}
	return result
}
func (r *Resolver) Agent() generated.AgentResolver { return &agentResolver{r} }

type agentResolver struct{ *Resolver }

func (r *agentResolver) Listed(_ context.Context, obj *model.Agent) (bool, error) {
	if obj.Header == nil || obj.Header.Listed == nil {
		return false, domain.ErrForbidden
	}
	return *obj.Header.Listed, nil
}

func (r *agentResolver) SearchVisibility(_ context.Context, obj *model.Agent) (model.SearchVisibility, error) {
	if obj.Header == nil || obj.Header.Discovery == nil {
		return "", domain.ErrForbidden
	}
	return *searchVisibility(obj.Header), nil
}

// discoveryVisibility serves the stored discovery scope (the import rule's mapping).
var discoveryVisibility = map[string]model.SearchVisibility{"public": model.SearchVisibilityPublic,
	"own_organization": model.SearchVisibilityAccount, "direct_link": model.SearchVisibilityHidden}

func searchVisibility(n *app.NodeHeader) *model.SearchVisibility {
	if n.Discovery == nil {
		return nil
	}
	visibility := discoveryVisibility[*n.Discovery]
	return &visibility
}

func (r *agentResolver) Engine(_ context.Context, obj *model.Agent) (*model.AiEngine, error) {
	p := actorPublicFields(obj.Header)
	if p.Agent == nil || len(p.Agent.Engine) == 0 {
		return nil, nil
	}
	raw := p.Agent.Engine
	var result *model.AiEngine
	err := json.Unmarshal(raw, &result)
	return result, err
}
func (r *agentResolver) Account(ctx context.Context, obj *model.Agent) (*model.AccountSummary, error) {
	if obj.Header == nil {
		return nil, nil
	}
	return actorAccount(ctx, obj.Header, obj.Document)
}

func (r *agentResolver) Memberships(_ context.Context, obj *model.Agent) ([]model.SpaceMembership, error) {
	return bootActorMemberships(obj.Header, obj.Document), nil
}
func (r *agentResolver) ModelCard(_ context.Context, obj *model.Agent) (*model.AgentModelCard, error) {
	p := actorPublicFields(obj.Header)
	if p.Agent == nil || len(p.Agent.ModelCard) == 0 {
		return nil, nil
	}
	var result *model.AgentModelCard
	err := json.Unmarshal(p.Agent.ModelCard, &result)
	return result, err
}

func (r *userResolver) Account(ctx context.Context, obj *model.User) (*model.AccountSummary, error) {
	return actorAccount(ctx, obj.Header, obj.Document)
}

func (r *organizationResolver) Account(ctx context.Context, obj *model.Organization) (*model.AccountSummary, error) {
	return actorAccount(ctx, obj.Header, obj.Document)
}

// actorAccount is Actor.account: the face's own field verdict, then the account its root
// read, null when unreadable; a face whose root read no accounts answers the not-built marker.
func actorAccount(ctx context.Context, header *app.NodeHeader, document app.BootDocument) (*model.AccountSummary, error) {
	if !header.CanReadField("account") {
		return nil, nil
	}
	operation, fields := graphql.GetOperationContext(ctx), graphql.GetFieldContext(ctx).Field.Selections
	if id, answered := header.Details.SelectedReferences["account"]; answered && selectsOnly(operation, fields, "AccountSummary", "id") {
		if id == nil {
			return nil, nil
		}
		return &model.AccountSummary{ID: *id}, nil
	}
	account := header.Details.Account
	switch {
	case !header.Details.AccountRead: // a face no path collected the account of
		return nil, &app.RemovedReadPathError{Site: "subtree-owners", Refusal: domain.ErrUnavailable}
	case account == nil:
		return nil, nil
	}
	return accountSummary(account, document)
}
