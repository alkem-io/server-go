package resolver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *queryResolver) Viewer(ctx context.Context) (*model.Viewer, error) {
	operation := graphql.GetOperationContext(ctx)
	selection, actor, settings, recent := viewerSelection(operation, graphql.GetFieldContext(ctx).Field.Selections)
	document, err := r.Svc.Viewer.Viewer(ctx, selection, recent)
	if err != nil {
		return nil, err
	}
	return viewerModel(operation, document, actor, settings)
}

func viewerModel(operation *graphql.OperationContext, document *app.ViewerDocument, actor []ast.SelectionSet, settings []string) (*model.Viewer, error) {
	identity := document.Identity
	result := &model.Viewer{
		ID: document.ID,
		Session: &model.SessionInfo{
			Authenticated: document.Session.Authenticated,
			IssuedAt:      document.Session.IssuedAt,
			Fresh:         document.Session.Fresh,
			AuthMethods:   document.Session.AuthMethods,
		},
		Language:           identity.Language,
		PlatformRoles:      document.PlatformRoles,
		PlatformPrivileges: document.PlatformPrivileges,
	}
	if access := document.Matrix; access != nil {
		result.Matrix = &model.MatrixAccess{UserID: access.UserID, SessionBaseURL: access.SessionBaseURL, ExpiresAt: access.ExpiresAt}
	}
	if identity.Actor != nil {
		result.Actor = bootActor(identity.Actor, identity.Headers)
		if err := checkFace(operation, actor, identity.Actor, settings...); err != nil {
			return nil, err
		}
	}
	if identity.HomeSpace != nil {
		result.HomeSpace = bootSpace(identity.HomeSpace, identity.Headers)
	}
	if document.Account != nil {
		var err error
		if result.Account, err = accountSummary(document.Account, identity.Headers); err != nil {
			return nil, err
		}
	}
	var err error
	result.RecentSpaces, err = recentSpaceCards(document.Recent)
	return result, err
}

func (*viewerResolver) PageStatus(ctx context.Context, viewer *model.Viewer) (*model.ViewerPageStatus, error) {
	if app.ActorFrom(ctx).Anonymous || !viewer.Session.Authenticated {
		return nil, nil
	}
	return &model.ViewerPageStatus{}, nil
}

func (r *Resolver) ViewerPageStatus() generated.ViewerPageStatusResolver {
	return &viewerPageStatusResolver{&viewerResolver{r}}
}

type viewerPageStatusResolver struct{ *viewerResolver }

func (r *viewerPageStatusResolver) Unread(ctx context.Context, _ *model.ViewerPageStatus) (*model.UnreadCounts, error) {
	return r.viewerResolver.Unread(ctx, nil)
}

func (r *viewerPageStatusResolver) PendingInvitations(ctx context.Context, _ *model.ViewerPageStatus) ([]model.MembershipRequest, error) {
	return r.viewerResolver.PendingInvitations(ctx, nil)
}

func (r *viewerPageStatusResolver) PendingApplications(ctx context.Context, _ *model.ViewerPageStatus) ([]model.MembershipRequest, error) {
	return r.viewerResolver.PendingApplications(ctx, nil)
}

func (r *viewerPageStatusResolver) SecondFactorRequirement(ctx context.Context, _ *model.ViewerPageStatus) (*model.SecondFactorRequirement, error) {
	return r.viewerResolver.SecondFactorRequirement(ctx, nil)
}

func (r *viewerResolver) SecondFactorRequirement(ctx context.Context, _ *model.Viewer) (*model.SecondFactorRequirement, error) {
	status, err := r.Svc.ActorAdmission.SecondFactorRequirement(ctx, app.ActorFrom(ctx), false)
	if err != nil {
		return nil, err
	}
	return &model.SecondFactorRequirement{Covered: status.Deadline != nil, Deadline: status.Deadline,
		Satisfied: status.Satisfied, SecondWayNeeded: status.SecondWayNeeded}, nil
}

// RecentSpaces is the viewer's recent participation: the page statement's recent list, each space's card and its
// latest own activity there.
func (r *viewerResolver) RecentSpaces(_ context.Context, viewer *model.Viewer, first *int) ([]model.RecentSpace, error) {
	size, err := recentFirst(first)
	if err != nil {
		return nil, err
	}
	return viewer.RecentSpaces[:min(size, len(viewer.RecentSpaces))], nil
}

func recentSpaceCards(page *app.SubtreePage) ([]model.RecentSpace, error) {
	if page == nil {
		return []model.RecentSpace{}, nil
	}
	result := make([]model.RecentSpace, 0, len(page.Rows))
	parents := map[uuid.UUID]*model.Space{}
	for _, row := range page.Rows {
		header := page.Headers[row.ID]
		if header == nil || header.Details.LastParticipatedAt == nil {
			return nil, fmt.Errorf("recent space %s without its participation: %w", row.ID, domain.ErrUnavailable)
		}
		result = append(result, model.RecentSpace{Space: bootSpaceWith(header, page.Headers, parents), LastParticipatedAt: *header.Details.LastParticipatedAt})
	}
	return result, nil
}

// recentFirst is recentSpaces' size: the schema default 5 when absent.
func recentFirst(value any) (int, error) {
	switch first := value.(type) {
	case nil:
		return 5, nil
	case *int:
		if first == nil {
			return 5, nil
		}
		return *first, nil
	default:
		return graphql.UnmarshalInt(value)
	}
}

// accountSummary is the AccountSummary of an account the root read: its host, the
// account's actor, faced by the root's page; its verdicts; canCreate and entitlements when readable; hosted from the page.
func accountSummary(account *app.ViewerAccount, headers app.BootDocument) (*model.AccountSummary, error) {
	result := &model.AccountSummary{ID: account.ID, CanAcceptTransfer: account.CanAcceptTransfer,
		ExternalSubscriptionLinked: account.SubscriptionLinked, Hosted: bootHosted(&account.Hosted, headers), Account: account}
	if account.HostID != nil {
		if host := headers.Actor(*account.HostID); host != nil {
			result.Host = bootActor(host, headers)
		}
	}
	if len(account.CanCreate) > 0 {
		if err := json.Unmarshal(account.CanCreate, &result.CanCreate); err != nil {
			return nil, err
		}
	}
	if len(account.Entitlements) > 0 {
		return result, json.Unmarshal(account.Entitlements, &result.Entitlements)
	}
	return result, nil
}

// selectsField reports whether a selection names the field (aliases and fragments included).
func selectsField(operation *graphql.OperationContext, name string, parts ...ast.SelectionSet) bool {
	return slices.ContainsFunc(collectParts(operation, parts, nil), func(f graphql.CollectedField) bool { return f.Name == name })
}

// viewerSelection is the viewer's actor face (ActorFields nil without actor data), its selections and the settings it reads.
func viewerSelection(operation *graphql.OperationContext, parts ...ast.SelectionSet) (app.SpaceSelection, []ast.SelectionSet, []string, *app.ViewerRecentSelection) {
	var homeCard, recentCards, actor []ast.SelectionSet
	var first int
	selection, settings, home := app.SpaceSelection{Fields: []string{}, Can: []string{}}, []string{}, []string{}
	for _, field := range collectParts(operation, parts, nil) {
		switch field.Name {
		case "actor":
			actor = append(actor, field.Selections)
		case "account": // a selected Viewer.account is an account read, its id alone included; its merged children as Actor.account's
			addAccountFields(operation, field.Selections, &selection)
		case "platformRoles", "platformPrivileges":
			selection.Platform = true
		case "recentSpaces":
			size, _ := recentFirst(field.ArgumentMap(operation.Variables)["first"]) // validated before any root read
			first = max(first, size)
			for _, card := range graphql.CollectFields(operation, field.Selections, []string{"RecentSpace"}) {
				if card.Name == "space" {
					recentCards = append(recentCards, card.Selections)
				}
			}
		case "homeSpace":
			homeCard = append(homeCard, field.Selections)
			home = []string{"settings.home_space.id"}
			fallthrough
		case "language":
			settings = []string{"settings"}
		}
	}
	if len(actor) > 0 || len(settings) > 0 {
		// the actor face collector: its fields, facets, relation fields and Actor.account (the viewer's own account)
		selectActorFace(operation, actor, &selection)
		selection.ActorSettingsInternal = len(settings) > 0 && !slices.Contains(selection.ActorFields, "settings")
		// never nil once the actor is selected, even when it selects only relation fields
		fields := slices.Concat(selection.ActorFields, settings, home)
		selection.ActorFields = append(make([]string, 0, len(fields)), slices.Compact(slices.Sorted(slices.Values(fields)))...)
	}
	if len(homeCard) > 0 {
		space := spaceSelection(operation, homeCard...)
		selection.Fields, selection.Facets = space.Fields, space.Facets
	}
	var recent *app.ViewerRecentSelection
	if first > 0 {
		recent = &app.ViewerRecentSelection{First: first, SpaceSelection: spaceSelection(operation, recentCards...)}
	}
	return selection, actor, settings, recent
}

// platformFields are the actor relation fields one statement serves for a root's actors (ReadActorPlatformFields);
// each one's declaration decides where its verdict is evaluated.
var platformFields = append([]string{"memberships", "organizations", "associates", "admins", "owners", "spacesLed", "spacesMemberOf", "associateCount", "hosted"},
	app.ActorDetailFields...)

// platformSelection is what an actor face asks of its relation fields: their names, the relation fields asked of the actors
// they list (riding the same statement), and the faces of the spaces and actors they list; nil when none is selected.
func platformSelection(operation *graphql.OperationContext, actor ...ast.SelectionSet) *app.PlatformSelection {
	var selection *app.PlatformSelection
	for _, field := range collectParts(operation, actor, nil) {
		if !slices.Contains(platformFields, field.Name) {
			continue
		}
		if selection == nil {
			// the listed faces are read even when they select only relation or detail fields
			selection = &app.PlatformSelection{Targets: app.SpaceSelection{Fields: []string{"id"}, Can: []string{}, ActorFields: []string{"id"}}}
		}
		selection.Fields = append(selection.Fields, app.DetailReadField(field.Name))
		if field.Name == "hosted" { // the hosted rows' faces
			selection.Targets = app.MergeSelections(selection.Targets, hostedRows(operation, field))
			continue
		}
		listed := []ast.SelectionSet{field.Selections} // spacesLed, spacesMemberOf, associates, admins, owners list their faces directly
		switch field.Name {
		case "memberships":
			listed = selectedChildren(operation, listed, "space")
		case "organizations":
			listed = selectedChildren(operation, listed, "organization")
		}
		listedFaces := nodeSelection(operation, listed...)
		selection.Targets = app.MergeSelections(selection.Targets, listedFaces)
		if listedFaces.Account { // the account demand stays with the relation field that selected it
			selection.AccountFields = append(selection.AccountFields, field.Name)
		}
		if nested := listedFaces.PlatformFields; nested != nil { // the targets' own relation fields and the faces they list
			selection.Targets = app.MergeSelections(selection.Targets, nested.Targets)
			for _, name := range nested.Fields {
				if !slices.Contains(selection.TargetFields, name) {
					selection.TargetFields = append(selection.TargetFields, name)
				}
			}
		}
	}
	return selection
}

// hostedSelection collects the space, catalogue and actor fields of the account's hosted rows in one page.
func hostedSelection(operation *graphql.OperationContext, selections ast.SelectionSet) *app.SpaceSelection {
	for _, field := range graphql.CollectFields(operation, selections, nil) {
		if field.Name == "hosted" {
			selection := hostedRows(operation, field)
			return &selection
		}
	}
	return nil
}

// hostedRows is what an account's hosted field selects of its rows: the spaces' and catalogues' faces and the agents'.
func hostedRows(operation *graphql.OperationContext, hosted graphql.CollectedField) app.SpaceSelection {
	var spaces, agents []ast.SelectionSet
	for _, kind := range graphql.CollectFields(operation, hosted.Selections, nil) {
		if kind.Name == "agents" {
			agents = append(agents, kind.Selections)
		} else {
			spaces = append(spaces, kind.Selections)
		}
	}
	selection := spaceSelection(operation, spaces...)
	fields, facets := actorFieldsAndFacets(operation, agents) // beside the packs' and homepages' hosts
	selection.ActorFields, selection.ActorFacets = append(selection.ActorFields, fields...), append(selection.ActorFacets, facets...)
	return selection
}

func (r *Resolver) AccountSummary() generated.AccountSummaryResolver {
	return &accountSummaryResolver{r}
}

type accountSummaryResolver struct{ *Resolver }

// Hosted is the account's hosted resources as its read listed them, read in full by every path that selects it.
func (*accountSummaryResolver) Hosted(_ context.Context, obj *model.AccountSummary) (*model.HostedResources, error) {
	return obj.Hosted, nil
}

// PlanAssignments answers the account's plan assignments under planAssignments' own field verdict (ACCOUNT-LICENSE-READ):
// refused without it, so a denial is never an empty list; not read, not available yet.
func (*accountSummaryResolver) PlanAssignments(_ context.Context, obj *model.AccountSummary) ([]model.PlanAssignment, error) {
	switch {
	case obj.Account == nil:
		return nil, domain.ErrUnavailable
	case !obj.Account.AssignmentsAllowed:
		return nil, domain.ErrForbidden
	case obj.Account.Assignments == nil:
		return nil, domain.ErrUnavailable
	}
	return bootPlanAssignments(obj.Account.Assignments), nil
}
