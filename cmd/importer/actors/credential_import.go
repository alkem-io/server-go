package actors

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/domain/entity"
)

var CredentialMappings = map[string][3]string{
	"platform-roles-admin":         {"roles-admin", "platform", ""},
	"platform-content-full-access": {"content-full-access", "platform", ""},
	"platform-resource-admin":      {"resource-admin", "platform", ""},
	"platform-settings-admin":      {"settings-admin", "platform", ""},
	"platform-operations-admin":    {"operations-admin", "platform", ""},
	"platform-users-admin":         {"users-admin", "platform", ""},
	"platform-support":             {"support", "platform", ""},
	"platform-license-manager":     {"license-manager", "platform", ""},
	"platform-spaces-reader":       {"spaces-reader", "platform", ""},
	"platform-audit-reader":        {"audit-reader", "platform", ""},
	"feature-beta-tester":          {"feature-beta-tester", "platform", ""},
	"feature-virtual-assistant":    {"feature-virtual-assistant", "platform", ""},
	"feature-organization-creator": {"feature-organization-creator", "platform", ""},
	"feature-vc-campaign":          {"feature-vc-campaign", "platform", ""},
	"user-self":                    {"owner", "user", ""},
	"account-admin":                {"admin", "account", ""},
	"account-license-plus":         {"defer", "account", "licensing"},
	"organization-owner":           {"owner", "organization", ""},
	"organization-admin":           {"admin", "organization", ""},
	"organization-associate":       {"associate", "organization", ""},
	"space-admin":                  {"admin", "space", ""},
	"space-member":                 {"member", "space", ""},
	"space-lead":                   {"lead", "space", ""},
	"space-invitee":                {"invitee", "space", ""},
	// The legacy credential names the parent space (role.set.service.ts:804-826,1598-1614): its holder is inviter there.
	"space-subspace-admin": {"inviter", "space", ""},
	"global-anonymous":     {"implicit", "", ""},
	"global-registered":    {"implicit", "", ""},
	"user-group-member":    {"drop", "", ""},

	"space-license-free":                  {"defer", "space", "licensing"},
	"space-license-plus":                  {"defer", "space", "licensing"},
	"space-license-premium":               {"defer", "space", "licensing"},
	"space-license-enterprise":            {"defer", "space", "licensing"},
	"space-feature-whiteboard-multi-user": {"defer", "space", "licensing"},
	"space-feature-memo-multi-user":       {"defer", "space", "licensing"},
	"space-feature-save-as-template":      {"defer", "space", "licensing"},
	"space-feature-virtual-contributors":  {"defer", "space", "licensing"},
	"space-feature-office-documents":      {"defer", "space", "licensing"},
	"space-feature-memo-signing":          {"defer", "space", "licensing"},
}

// Credentials imports the held role credentials once every holder and resource family has loaded; holder and
// resource kinds, and the space tree the ancestor MEMBER closure follows, are read from the target.
func Credentials(ctx context.Context, source, target pgx.Tx, report Report) error {
	rows, err := target.Query(ctx, `SELECT e.id,e.entity_type::text,CASE WHEN e.entity_type='space' AND p.entity_type='space' THEN p.id END
 FROM entity e JOIN entity p ON p.id=e.parent_id
 WHERE e.entity_type IN ('platform','user','organization','account','space','virtual_contributor')`)
	if err != nil {
		return err
	}
	kinds, parents := map[uuid.UUID]string{}, map[uuid.UUID]*uuid.UUID{}
	ids := make([]uuid.UUID, 0, 1024)
	var id uuid.UUID
	var kind string
	var parent *uuid.UUID
	_, err = pgx.ForEachRow(rows, []any{&id, &kind, &parent}, func() error {
		kinds[id] = kind
		switch kind {
		case "space":
			parents[id] = parent
		case "user", "organization", "virtual_contributor":
			ids = append(ids, id)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Spaces carry regenerated ids; legacy credentials name the legacy space id.
	spaces := map[uuid.UUID]uuid.UUID{}
	var legacy, current uuid.UUID
	rows, err = target.Query(ctx, `SELECT source_id,target_id FROM import_entity_ids WHERE source_table IN ('space','template_content_space')`)
	if err != nil {
		return err
	}
	if _, err = pgx.ForEachRow(rows, []any{&legacy, &current}, func() error {
		spaces[legacy] = current
		return nil
	}); err != nil {
		return err
	}
	spaceIDs := slices.Collect(maps.Keys(spaces))
	ids = append(ids, spaceIDs...)
	var issuer uuid.UUID
	if err = target.QueryRow(ctx, `SELECT entity_id FROM entity_marker WHERE name='legacy-unrecorded-issuer'`).Scan(&issuer); err != nil {
		return err
	}
	openInvitations, err := importedOpenInvitations(ctx, target)
	if err != nil {
		return err
	}
	grants, err := readImportCredentials(ctx, source, ids, spaceIDs, spaces, report, kinds, issuer, parents, openInvitations)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(grants)
	if err != nil {
		return err
	}
	if _, err = target.Exec(ctx, `INSERT INTO credential(id,actor_id,resource_id,role,issued_by,expires_at,created_at,granted_via)
 SELECT "IDs"[1],"Holder","Resource","Kind"::authz_credential_role,"Issuer","Expires","CreatedAt","GrantedVia"
 FROM jsonb_to_recordset($1::jsonb) g("IDs" uuid[],"Holder" uuid,"Resource" uuid,"Kind" text,"Issuer" uuid,"Expires" timestamptz,"CreatedAt" timestamptz,"GrantedVia" uuid)`,
		pgx.QueryExecModeSimpleProtocol, string(payload)); err != nil {
		return err
	}
	// A user owns itself and its account, an organization its account; the imported credential, when present, wins.
	owners, err := target.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,issued_by)
 SELECT id,id,'owner'::authz_credential_role,$1::uuid FROM entity WHERE entity_type='user'
 UNION ALL SELECT parent_id,id,'owner',$1 FROM entity WHERE entity_type='account'
 ON CONFLICT(actor_id,role,resource_id) DO NOTHING`, issuer)
	report["canonical_credential"] = Count{Written: int64(len(grants)) + owners.RowsAffected()}
	return err
}

type importCredential struct {
	IDs              []uuid.UUID
	Holder           uuid.UUID
	Kind             string
	Resource, Issuer *uuid.UUID
	Expires          *time.Time
	CreatedAt        time.Time
	GrantedVia       *uuid.UUID
}

func importedOpenInvitations(ctx context.Context, target pgx.Tx) (map[[2]uuid.UUID][]uuid.UUID, error) {
	rows, err := target.Query(ctx, `SELECT r.actor_id,e.parent_id,array_agg(r.id)
 FROM membership_request r JOIN entity e USING(id)
 WHERE r.kind='membership_invitation' AND r.state IN ('invited','accepting') AND r.actor_id IS NOT NULL
 GROUP BY r.actor_id,e.parent_id`)
	if err != nil {
		return nil, err
	}
	invitations := map[[2]uuid.UUID][]uuid.UUID{}
	var actor, resource uuid.UUID
	var requests []uuid.UUID
	_, err = pgx.ForEachRow(rows, []any{&actor, &resource, &requests}, func() error {
		invitations[[2]uuid.UUID{actor, resource}] = requests
		return nil
	})
	return invitations, err
}

func readImportCredentials(ctx context.Context, source pgx.Tx, ids, spaceIDs []uuid.UUID, spaces map[uuid.UUID]uuid.UUID, report Report,
	kinds map[uuid.UUID]string, issuer uuid.UUID, parents map[uuid.UUID]*uuid.UUID,
	openInvitations map[[2]uuid.UUID][]uuid.UUID) ([]importCredential, error) {
	rows, err := source.Query(ctx, `SELECT array_agg(id ORDER BY "createdDate",id),"actorId",type,NULLIF("resourceID",'')::uuid,
 (array_agg(issuer::uuid ORDER BY "createdDate",id))[1],(array_agg(expires ORDER BY "createdDate",id))[1],min("createdDate"),NULL::uuid
 FROM admitted.credential WHERE "actorId"=ANY($1::uuid[]) OR NULLIF("resourceID",'')::uuid IN
 (SELECT id FROM admitted.organization UNION ALL SELECT "accountID" FROM admitted.organization)
 OR NULLIF("resourceID",'')::uuid=ANY($2::uuid[]) GROUP BY "actorId",type,"resourceID"
 ORDER BY "actorId",type,"resourceID"`, ids, spaceIDs)
	if err != nil {
		return nil, err
	}
	grants, err := pgx.CollectRows(rows, pgx.RowToStructByPos[importCredential])
	if err != nil {
		return nil, err
	}
	desired := []importCredential{}
	for _, credential := range grants {
		mapping, declared := CredentialMappings[credential.Kind]
		if !declared {
			return nil, fmt.Errorf("undeclared credential type %s", credential.Kind)
		}
		key := "credential/" + credential.Kind
		count := report[key]
		count.Read += int64(len(credential.IDs))
		if mapping[1] == "platform" {
			credential.Resource = &entity.PlatformID
		}
		credential.rehome(spaces)
		carried, reason := disposition(&credential, mapping, kinds, openInvitations)
		if carried || reason != "" { // plan credentials are PLN01's (accounts family)
			area := report["MEM01"]
			area.Read += int64(len(credential.IDs))
			if carried {
				area.Written += int64(len(credential.IDs))
			}
			report["MEM01"] = area
		}
		if !carried {
			count.Skipped += int64(len(credential.IDs))
			count.SkippedIDs = append(count.SkippedIDs, credential.IDs...)
			if reason != "" {
				report.Refuse("MEM01", reason, credential.IDs...)
			}
		} else {
			count.Written++
			count.AlteredIDs = append(count.AlteredIDs, credential.IDs[1:]...)
			credential.Kind = mapping[0]
			if credential.Issuer == nil {
				credential.Issuer = &issuer
			}
			desired = append(desired, credential)
		}
		report[key] = count
	}
	return addAncestorMembers(desired, parents, issuer, report)
}

// disposition says whether a mapped credential lands as a credential row, and otherwise why not. Plan and feature
// credentials land as plan assignments (accounts family), so they carry no refusal reason here.
func disposition(c *importCredential, mapping [3]string, kinds map[uuid.UUID]string, openInvitations map[[2]uuid.UUID][]uuid.UUID) (bool, string) {
	switch {
	case mapping[0] == "defer" && mapping[2] == "licensing":
		return false, ""
	case mapping[0] == "implicit":
		return false, "implicit_audience"
	case mapping[0] == "drop":
		return false, "retired_user_group"
	case kinds[c.Holder] == "":
		return false, "unloaded_holder"
	case c.Resource == nil || kinds[*c.Resource] == "":
		return false, "unloaded_resource"
	case kinds[*c.Resource] != mapping[1]:
		return false, "resource_kind_mismatch"
	case mapping[0] == "invitee":
		requests := openInvitations[[2]uuid.UUID{c.Holder, *c.Resource}]
		switch len(requests) {
		case 0:
			return false, "no_open_invitation"
		case 1:
			c.GrantedVia = &requests[0]
		default:
			return false, "ambiguous_open_invitation"
		}
	}
	return true, ""
}

// rehome moves a credential naming a legacy space id to that space's regenerated target id.
func (c *importCredential) rehome(spaces map[uuid.UUID]uuid.UUID) {
	if c.Resource != nil {
		if mapped, ok := spaces[*c.Resource]; ok {
			c.Resource = &mapped
		}
	}
	if mapped, ok := spaces[c.Holder]; ok {
		c.Holder = mapped
	}
}

func addAncestorMembers(grants []importCredential, parents map[uuid.UUID]*uuid.UUID, issuer uuid.UUID, report Report) ([]importCredential, error) {
	members := map[[2]uuid.UUID]bool{}
	for _, grant := range grants {
		if grant.Kind == "member" {
			members[[2]uuid.UUID{grant.Holder, *grant.Resource}] = true
		}
	}
	var added []uuid.UUID
	stamp := time.Now().UTC()
	for _, grant := range grants {
		if grant.Kind != "member" {
			continue
		}
		for parent := parents[*grant.Resource]; parent != nil; parent = parents[*parent] {
			key := [2]uuid.UUID{grant.Holder, *parent}
			if members[key] {
				continue
			}
			id, err := uuid.NewV7()
			if err != nil {
				return nil, fmt.Errorf("ancestor membership ID: %w", err)
			}
			members[key] = true
			grants = append(grants, importCredential{IDs: []uuid.UUID{id}, Holder: grant.Holder, Resource: parent, Kind: "member", Issuer: &issuer, CreatedAt: stamp})
			added = append(added, id)
		}
	}
	report["credential/import_created_ancestor_member"] = Count{Written: int64(len(added)), AlteredIDs: added}
	return grants, nil
}
