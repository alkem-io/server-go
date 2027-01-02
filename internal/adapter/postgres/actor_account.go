package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// actorAccount is one account row's face: its host, verdicts, entitlements (marshalled here, never in SQL) and hosted ids.
func actorAccount(row sqlc.ReadActorAccountsRow) *app.ViewerAccount {
	account := &app.ViewerAccount{ID: row.ID, HostID: &row.Host, CanAcceptTransfer: row.CanAcceptTransfer,
		SubscriptionLinked: row.SubscriptionLinked, AssignmentsAllowed: row.PlanAssignments}
	if row.EntitlementNames != nil {
		type entitlement struct {
			Name  string `json:"name"`
			Limit *int32 `json:"limit"`
			Usage *int32 `json:"usage"`
		}
		entitlements := make([]entitlement, len(row.EntitlementNames))
		for i, name := range row.EntitlementNames {
			entitlements[i] = entitlement{Name: name}
			if row.EntitlementLimits[i] >= 0 { // -1 is unlimited
				entitlements[i].Limit = &row.EntitlementLimits[i]
			}
			if row.EntitlementUsages[i] >= 0 { // -1 is no declared usage source
				entitlements[i].Usage = &row.EntitlementUsages[i]
			}
		}
		account.Entitlements, _ = json.Marshal(entitlements) // a slice of plain structs always marshals
	}
	if row.HostedSpaces != nil {
		account.Hosted = app.ViewerHosted{Spaces: row.HostedSpaces, Agents: row.HostedAgents, Packs: row.HostedPacks, Homepages: row.HostedHomepages}
	}
	return account
}

// accountPlanAssignment is a plan assignment row of ReadActorAccounts with its plan; a flag entitlement has no quantity.
func accountPlanAssignment(row sqlc.ReadActorAccountsRow) app.SpacePlanAssignment {
	plan := planFromRow(sqlc.LicensePlan{ID: *row.Plan, Name: *row.PlanName, Scope: row.PlanScope.AuthzEntityType, Tier: row.PlanTier,
		SortOrder: *row.PlanSortOrder, Enabled: *row.PlanEnabled, RequiresContact: *row.PlanRequiresContact,
		AutoAssignTo: row.PlanAutoAssignTo, Pricing: row.PlanPricing})
	for i, name := range row.PlanEntitlements {
		entitlement := app.PlanEntitlement{Name: name}
		if !row.PlanFlags[i] {
			quantity := row.PlanQuantities[i]
			entitlement.Quantity = &quantity
		}
		plan.Entitlements = append(plan.Entitlements, entitlement)
	}
	return app.SpacePlanAssignment{ID: *row.Assignment, Plan: plan, AssignedAt: *row.AssignedAt, ExpiresAt: row.ExpiresAt, ExternalRef: row.ExternalRef}
}

// ReadActorAccounts reads each actor's account as the request actor reads it; an unreadable one is absent. The owners in
// plans also get their account's plan assignments where its planAssignments verdict allows them.
func (s *Store) ReadActorAccounts(ctx context.Context, actors, hosted, plans []uuid.UUID, details bool) (map[uuid.UUID]*app.ViewerAccount, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (map[uuid.UUID]*app.ViewerAccount, error) {
		rows, err := bound.q.ReadActorAccounts(ctx, sqlc.ReadActorAccountsParams{Actors: actors, Hosted: hosted, Plans: plans, Details: details})
		if err != nil {
			return nil, mapErr(err)
		}
		accounts := make(map[uuid.UUID]*app.ViewerAccount, len(actors))
		creation := make(map[uuid.UUID]accountCreation, len(actors))
		for _, row := range rows {
			if accounts[row.Actor] == nil {
				account := actorAccount(row)
				if account.AssignmentsAllowed && slices.Contains(plans, row.Actor) {
					account.Assignments = []app.SpacePlanAssignment{}
				}
				accounts[row.Actor] = account
			}
			if row.Assignment != nil {
				accounts[row.Actor].Assignments = append(accounts[row.Actor].Assignments, accountPlanAssignment(row))
				continue
			}
			if row.CreationKind == "" {
				continue
			}
			var remaining *int32
			if row.CreationRemaining >= 0 {
				remaining = &row.CreationRemaining
			}
			options := creation[row.Actor]
			options.add(row.CreationKind, row.CreationName, row.CreationPermitted, row.CreationAvailable, remaining)
			creation[row.Actor] = options
		}
		for actor, account := range accounts {
			var err error
			account.CanCreate, err = creation[actor].document()
			if err != nil {
				return nil, err
			}
		}
		return accounts, nil
	})
}

// ReadViewerPlatform reads platform access together with any selected settings facts.
func (s *Store) ReadViewerPlatform(ctx context.Context, actor uuid.UUID, face *app.NodeHeader, settingsSelected bool) (roles, privileges []string, err error) {
	row, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (sqlc.ReadActorSettingFactsRow, error) {
		params := sqlc.ReadActorSettingFactsParams{PlatformActor: &actor}
		if settingsSelected {
			appendActorSettingOwner(&params, face)
		}
		return readActorSettingFacts(ctx, bound, app.BootDocument{actor: face}, params)
	})
	return row.PlatformRoles, row.PlatformPrivileges, err
}

func (s *Store) ReadViewerCredentials(ctx context.Context, actor uuid.UUID) (app.ViewerCredentials, error) {
	row, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (sqlc.ReadViewerCredentialsRow, error) {
		return bound.q.ReadViewerCredentials(ctx, actor)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ViewerCredentials{}, nil
	}
	if err != nil {
		return app.ViewerCredentials{}, mapErr(err)
	}
	providers := make([]string, 0, len(row.OidcProviders))
	for _, provider := range row.OidcProviders {
		if slices.Contains(s.deployment.Identity.OIDCProviders, provider) {
			providers = append(providers, provider)
		}
	}
	return app.ViewerCredentials{CredentialTypes: row.CredentialTypes, OIDCProviders: providers}, nil
}

// ReadActorPlatformFields reads the root's actors' relation fields: per (actor, field) its verdict and the
// targets it lists with their live roles and earliest grant, or their authorized count.
func (s *Store) ReadActorPlatformFields(ctx context.Context, actors []uuid.UUID, fields, targetFields []string) (map[uuid.UUID]map[string]*app.PlatformField, error) {
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ActorPlatformFieldRowsRow, error) {
		return bound.q.ActorPlatformFieldRows(ctx, sqlc.ActorPlatformFieldRowsParams{Actors: actors, Fields: fields, TargetFields: targetFields,
			SignedOut: app.ActorFrom(ctx).Anonymous})
	})
	if err != nil {
		return nil, mapErr(err)
	}
	read := map[uuid.UUID]map[string]*app.PlatformField{}
	for _, row := range rows {
		if read[row.Actor] == nil {
			read[row.Actor] = map[string]*app.PlatformField{}
		}
		field := read[row.Actor][row.Field]
		if field == nil {
			field = &app.PlatformField{Allowed: row.Allowed}
			read[row.Actor][row.Field] = field
		}
		if row.Value != nil {
			field.Values = append(field.Values, *row.Value)
		}
		if row.Count != nil {
			field.Count = int(*row.Count)
		}
		if row.Target == nil {
			continue
		}
		if n := len(field.Rows); n == 0 || field.Rows[n-1].Target != *row.Target {
			field.Rows = append(field.Rows, app.PlatformRow{Target: *row.Target, JoinedAt: row.GrantedAt})
		}
		last := &field.Rows[len(field.Rows)-1]
		last.Roles = append(last.Roles, *row.Role)
		if row.GrantedAt != nil && row.GrantedAt.Before(*last.JoinedAt) { // a hosted row has no grant
			last.JoinedAt = row.GrantedAt
		}
	}
	return read, nil
}
