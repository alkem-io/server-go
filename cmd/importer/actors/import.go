package actors

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/notifications"
	"github.com/alkem-io/server-go/cmd/importer/spine"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

type Family func(context.Context, pgx.Tx, pgx.Tx, Report) error

func readOrganizations(ctx context.Context, source pgx.Tx, report Report) ([]organization, error) {
	rows, err := source.Query(ctx, organizationsSQL)
	if err != nil {
		return nil, err
	}
	organizations, err := pgx.CollectRows(rows, pgx.RowToStructByPos[organization])
	if err != nil {
		return nil, err
	}
	for _, org := range organizations {
		if org.VerificationState == nil {
			return nil, fmt.Errorf("organization verification: a legacy machine state has no declared organization:verification state")
		}
	}
	var verification Count
	err = source.QueryRow(ctx, `SELECT (SELECT count(*) FROM organization_verification),
 (SELECT count(*) FROM admitted.organization_verification),
 ARRAY(SELECT id FROM import_classification.organization_verification WHERE class='orphaned' ORDER BY id)`).Scan(&verification.Read, &verification.Written, &verification.SkippedIDs)
	verification.Skipped = int64(len(verification.SkippedIDs))
	report["organization_verification"] = verification
	return organizations, err
}

// publishSQL puts the admitted actor ids into the shared id map (spine contract): ids are preserved, the owner is the
// canonical tree parent (the platform for users and organizations, the host for an account).
const publishSQL = `
INSERT INTO import_entity_ids(source_table,source_id,target_id,owner_id)
 SELECT 'user',"ID","ID",platform_id() FROM import_users
 UNION ALL SELECT 'organization',"ID","ID",platform_id() FROM import_organizations
 UNION ALL SELECT 'account',"AccountID","AccountID","ID" FROM import_users
 UNION ALL SELECT 'account',"AccountID","AccountID","ID" FROM import_organizations;`

func (inputs Inputs) planUsers(ctx context.Context, source pgx.Tx, report Report) ([]User, error) {
	users, err := ReadUsers(ctx, source)
	if err != nil {
		return nil, err
	}
	prepareUserEmails(users, report)
	if inputs.kratos != nil {
		if err := inputs.kratos.matchUsers(ctx, users, report); err != nil {
			return nil, fmt.Errorf("prepare Kratos identities: %w", err)
		}
	}
	return users, nil
}

// PlanActors imports users and organizations with their accounts; it is the first family and also materializes the
// unrecorded-attribution actors every later family references.
func (inputs Inputs) PlanActors(ctx context.Context, source, target pgx.Tx, report Report) error {
	users, err := inputs.planUsers(ctx, source, report)
	if err != nil {
		return err
	}
	organizations, err := readOrganizations(ctx, source, report)
	if err != nil {
		return err
	}
	if err = projectActorSettings(ctx, target, report, users, organizations); err != nil {
		return err
	}
	profiles := map[uuid.UUID]uuid.UUID{}
	var unprofiled []uuid.UUID // PRO07: an account About comes from the account actor's own legacy profile
	account := func(id uuid.UUID, profile *uuid.UUID) {
		if profile == nil {
			unprofiled = append(unprofiled, id)
		} else {
			profiles[id] = *profile
		}
	}
	var unbound, designVersions []uuid.UUID
	var intents []spine.PreparedHandleIntent
	for i := range users {
		user := &users[i]
		profiles[user.ID] = user.SourceProfileID
		account(user.AccountID, user.AccountProfileID)
		if user.AuthenticationID == nil {
			unbound = append(unbound, user.ID)
		}
		if user.DesignVersion {
			designVersions = append(designVersions, user.ID)
		}
		intent := spine.PreparedHandleIntent{EntityID: user.ID, EntityType: "user", Scope: &entity.PlatformID, MintInput: &user.LegacyHandle, Kind: "user"}
		intent.Source.Table, intent.Source.Key = "user", &user.ID
		intents = append(intents, intent)
	}
	for i := range organizations {
		org := &organizations[i]
		profiles[org.ID] = org.SourceProfileID
		account(org.AccountID, org.AccountProfileID)
		intent := spine.PreparedHandleIntent{EntityID: org.ID, EntityType: "organization", Scope: &entity.PlatformID, MintInput: &org.LegacyHandle, Kind: "organization"}
		intent.Source.Table, intent.Source.Key = "organization", &org.ID
		intents = append(intents, intent)
	}
	if err = MintHandles(ctx, target, intents, report); err != nil {
		return err
	}
	if _, err = spine.MaterializeActors(ctx, target); err != nil {
		return err
	}
	payload, err := json.Marshal([]any{users, organizations})
	if err != nil {
		return err
	}
	_, err = target.Exec(ctx, userInsertSQL+userMetadataSQL+organizationInsertSQL+notifications.InsertSQL+publishSQL, pgx.QueryExecModeSimpleProtocol, string(payload))
	if err != nil {
		return err
	}
	maps.Copy(report, Report{
		"user":                          {Read: int64(len(users)), Written: int64(len(users)), AlteredIDs: report["user"].AlteredIDs},
		"notification_prefs":            {Read: int64(len(users)), Written: int64(len(users))},
		"account":                       {Read: int64(len(users) + len(organizations)), Written: int64(len(users) + len(organizations)), AlteredIDs: report["account"].AlteredIDs},
		"organization":                  {Read: int64(len(organizations)), Written: int64(len(organizations)), AlteredIDs: report["organization"].AlteredIDs},
		"identity_binding":              {Read: int64(len(users)), Written: int64(len(users) - len(unbound)), Skipped: int64(len(unbound)), SkippedIDs: unbound},
		"account_profile/source_absent": {Read: int64(len(unprofiled)), Skipped: int64(len(unprofiled)), SkippedIDs: unprofiled},
		"user_settings/design_version":  {Read: int64(len(designVersions)), Skipped: int64(len(designVersions)), SkippedIDs: designVersions},
	})
	if err := reportUserPreferences(ctx, target, report); err != nil {
		return err
	}
	return RegisterProfiles(ctx, target, profiles)
}

func reportUserPreferences(ctx context.Context, target pgx.Tx, report Report) error {
	var capabilities Count
	if err := target.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE choice_id IS NULL),
 COALESCE(array_agg(DISTINCT "ID") FILTER (WHERE choice_id IS NULL),'{}') FROM import_user_capabilities`).Scan(&capabilities.Read, &capabilities.Skipped, &capabilities.SkippedIDs); err != nil {
		return err
	}
	capabilities.Written = capabilities.Read - capabilities.Skipped
	report["user_settings/assistant_capability"] = capabilities
	var leads Count // the stored leads-message preference has no purpose left
	if err := target.QueryRow(ctx, `SELECT count(*),COALESCE(array_agg("ID" ORDER BY "ID"),'{}') FROM import_users
 WHERE "Notification" #> '{space,admin,communicationMessageReceived}' IS NOT NULL`).Scan(&leads.Skipped, &leads.SkippedIDs); err != nil {
		return err
	}
	leads.Read = leads.Skipped
	report["notification_prefs/space_lead_message_dropped"] = leads
	return nil
}

// prepareUserEmails preserves every legacy user and gives each email group at most one binding.
func prepareUserEmails(users []User, report Report) {
	groups := make(map[string][]int, len(users))
	for i, user := range users {
		groups[user.Email] = append(groups[user.Email], i)
	}
	var primaries, duplicates, unboundIdentities []uuid.UUID
	for _, email := range slices.Sorted(maps.Keys(groups)) {
		members := groups[email]
		if len(members) < 2 {
			continue
		}
		slices.SortFunc(members, func(a, b int) int {
			return cmp.Or(cmp.Compare(users[b].RoleCredentials, users[a].RoleCredentials),
				users[a].CreatedAt.Compare(users[b].CreatedAt), slices.Compare(users[a].ID[:], users[b].ID[:]))
		})
		primary := &users[members[0]]
		primary.AuthenticationID = primaryAuthenticationID(users, members)
		primaries = append(primaries, primary.ID)
		next := 1
		for _, member := range members[1:] {
			var alias string
			for {
				alias = fmt.Sprintf("duplicated_%d_%s", next, email)
				next++
				if _, exists := groups[alias]; !exists {
					break
				}
			}
			user := &users[member]
			if id := user.AuthenticationID; id != nil && (primary.AuthenticationID == nil || *id != *primary.AuthenticationID) {
				unboundIdentities = append(unboundIdentities, user.ID)
			}
			user.Email, user.AuthenticationID = alias, nil
			duplicates = append(duplicates, user.ID)
		}
	}
	report["user/duplicate_email_groups"] = Count{Read: int64(len(primaries)), Written: int64(len(primaries)), AlteredIDs: primaries}
	report["user/duplicate_email_users"] = Count{Read: int64(len(duplicates)), Written: int64(len(duplicates)), AlteredIDs: duplicates}
	report["user/duplicate_email_unbound_identity"] = Count{Read: int64(len(unboundIdentities)), Skipped: int64(len(unboundIdentities)), SkippedIDs: unboundIdentities}
}

// Keep the primary's binding. If it has none, transfer a binding only when the group has a single distinct identity.
func primaryAuthenticationID(users []User, rankedMembers []int) *uuid.UUID {
	if id := users[rankedMembers[0]].AuthenticationID; id != nil {
		return id
	}
	var identity *uuid.UUID
	for _, member := range rankedMembers[1:] {
		id := users[member].AuthenticationID
		if id == nil {
			continue
		}
		if identity != nil && *identity != *id {
			return nil
		}
		identity = id
	}
	return identity
}

func projectActorSettings(ctx context.Context, target pgx.Tx, report Report, users []User, organizations []organization) error {
	var userSchema, orgSchema []byte
	err := target.QueryRow(ctx, `SELECT
 (SELECT value_schema FROM attribute_type WHERE (namespace,name)=('core','user_settings')),
 (SELECT value_schema FROM attribute_type WHERE (namespace,name)=('core','org_settings'))`).Scan(&userSchema, &orgSchema)
	if err != nil {
		return err
	}
	schemas, err := kind.CompileSchemas(map[string][]byte{"core/user_settings": userSchema, "core/org_settings": orgSchema})
	if err != nil {
		return err
	}
	project := func(name string, raw *json.RawMessage) error {
		value, err := schemas.Overrides("core", name, *raw)
		if err != nil {
			return err
		}
		count := report[name]
		count.Read++
		if string(value) == "{}" {
			*raw = nil
			count.Skipped++
		} else {
			*raw = value
			count.Written++
		}
		report[name] = count
		return nil
	}
	for i := range users {
		if err := project("user_settings", &users[i].Settings); err != nil {
			return err
		}
	}
	for i := range organizations {
		if err := project("org_settings", &organizations[i].Settings); err != nil {
			return err
		}
	}
	return nil
}
