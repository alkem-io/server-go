package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestCreateCatalogueThroughPublicGraphQL(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	ctx := t.Context()
	var account, plan uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.admin).Scan(&account))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO license_plan(name,scope,tier) VALUES('Catalogue witness','account','feature') RETURNING id`).Scan(&plan))
	_, err := f.pool.Exec(ctx, `INSERT INTO plan_entitlement(plan_id,entitlement,quantity)
 VALUES($1,'account-innovation-pack',1),($1,'account-innovation-hub',1)`, plan)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO plan_assignment(plan_id,target_entity_id,assigned_by) VALUES($1,$2,$3)`, plan, account, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'content-full-access'),($2,platform_id(),'license-manager')`, f.member, f.outsider)
	require.NoError(t, err)

	const mutation = `mutation($input:CreateCatalogueInput!){createCatalogue(input:$input){
 id entityType
 ... on InnovationPack { url about { displayName description } listed searchVisibility tags links { uri } }
 ... on InnovationHub { url about { displayName } subdomain listed searchVisibility }
}}`
	type created struct {
		ID                         uuid.UUID
		EntityType, URL, Subdomain string
		Listed                     bool
		SearchVisibility           string
		Tags                       []string
		Links                      []struct{ URI string }
		About                      struct {
			DisplayName, Description string
		}
	}
	create := func(t *testing.T, actor uuid.UUID, in map[string]any) (created, []string, map[string]postPageStatement) {
		t.Helper()
		var result struct {
			Data   struct{ CreateCatalogue created }
			Errors []struct {
				Message    string
				Extensions struct{ Code string }
			}
		}
		trace := &postPageTrace{statements: make(map[string]postPageStatement)}
		request := context.WithValue(t.Context(), postPageTraceKey{}, trace)
		reply := f.graphql(t, request, actor, mutation, map[string]any{"input": in})
		require.NoError(t, json.Unmarshal(reply.Body.Bytes(), &result))
		codes := make([]string, 0, len(result.Errors))
		for _, failure := range result.Errors {
			codes = append(codes, failure.Extensions.Code)
			t.Logf("createCatalogue refusal %s: %s", failure.Extensions.Code, failure.Message)
		}
		return result.Data.CreateCatalogue, codes, trace.statements
	}
	assertSends := func(statements map[string]postPageStatement, expected int) {
		t.Helper()
		var sends int
		for name, query := range statements {
			switch name {
			case "begin", "commit", "rollback":
			default:
				sends += query.Calls
			}
		}
		require.Equal(t, expected, sends, "%v", statements)
	}
	input := func(kind, name string) map[string]any {
		var gqlType string
		switch kind {
		case "innovation_pack":
			gqlType = "INNOVATION_PACK"
		case "innovation_hub":
			gqlType = "INNOVATION_HUB"
		}
		return map[string]any{"account": account, "type": gqlType, "blueprint": map[string]any{
			"v": 1, "root": "catalogue", "nodes": []any{map[string]any{"key": "catalogue", "type": kind, "profile": map[string]any{"display_name": name}}},
		}}
	}
	hubInput := func(name, subdomain string, selection map[string]any) map[string]any {
		draft := input("innovation_hub", name)
		draft["subdomain"], draft["selection"] = subdomain, selection
		return draft
	}
	visible := map[string]any{"mode": "VISIBILITY", "statusFilter": []string{"DEMO", "ACTIVE"}}
	list := map[string]any{"mode": "LIST"}
	pack := input("innovation_pack", "Native catalogue pack")
	_, denied, denialTrace := create(t, f.outsider, pack)
	require.Equal(t, []string{"FORBIDDEN"}, denied)
	require.Equal(t, 1, denialTrace["ReadCatalogueCreation"].Calls)
	require.Equal(t, 1, denialTrace["DecideAccess"].Calls)

	digest := sha256.Sum256([]byte("disposable catalogue image"))
	key, source := hex.EncodeToString(digest[:]), uuid.New()
	require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,1,true)`, digest[:], key); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 VALUES($1,entity_bucket($2),$3,'image/png',1,'pack.png','{"format":"image/png","format_version":1,"imageWidth":128,"imageHeight":128}',$2,'attached')`, source, f.admin, digest[:])
		return err
	}))
	blueprint := pack["blueprint"].(map[string]any)
	root := blueprint["nodes"].([]any)[0].(map[string]any)
	root["profile"].(map[string]any)["description"] = "![Picture](blueprint-asset://" + key + ")"
	root["profile"].(map[string]any)["location"] = map[string]any{"country": "NL"}
	blueprint["assets"] = map[string]any{key: map[string]any{"digest": key, "size": 1}}
	blueprint["bindings"] = map[string]any{"assets": map[string]any{key: "/api/files/" + source.String()}}
	file := map[string]any{"owner": "catalogue", "asset": key, "role": "bad-slot"}
	blueprint["files"] = []any{file}
	blueprint["links"] = []any{map[string]any{"owner": "catalogue", "role": "reference", "uri": "https://example.test/pack"}}
	blueprint["labels"] = []any{map[string]any{"owner": "catalogue", "type": "core.tags", "name": "default", "value_text": "Hosted"}}
	_, rejected, brokenTrace := create(t, f.admin, pack)
	require.NotEmpty(t, rejected)
	require.Equal(t, 1, brokenTrace["InsertGraphPack"].Calls)
	var residue int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM entity WHERE entity_type='innovation_pack' AND parent_id=$1`, account).Scan(&residue))
	require.Zero(t, residue)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM file WHERE content_hash=$1`, digest[:]).Scan(&residue))
	require.Equal(t, 1, residue)
	file["role"] = "avatar"
	node, codes, trace := create(t, f.admin, pack)
	require.Empty(t, codes)
	require.Equal(t, "innovation_pack", node.EntityType)
	require.Equal(t, "Native catalogue pack", node.About.DisplayName)
	require.True(t, node.Listed)
	require.Equal(t, "ACCOUNT", node.SearchVisibility)
	require.Equal(t, []string{"Hosted"}, node.Tags)
	require.Len(t, node.Links, 1)
	require.Equal(t, "https://example.test/pack", node.Links[0].URI)
	var copied uuid.UUID
	var persisted bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT fp.id, e.parent_id=$2 AND e.created_by=$3 AND e.handle='native-catalogue-pack'
 AND fp.bucket_id=e.id AND fp.content_hash=$4 AND p.location->>'country'='NL'
 FROM entity e JOIN profile p ON p.entity_id=e.id JOIN file fp ON fp.id=p.avatar_file_id WHERE e.id=$1`,
		node.ID, account, f.admin, digest[:]).Scan(&copied, &persisted))
	require.True(t, persisted)
	require.NotEqual(t, source, copied)
	descriptionFile, ok := strings.CutPrefix(node.About.Description, "![Picture](/api/files/")
	require.True(t, ok)
	inline, err := uuid.Parse(strings.TrimSuffix(descriptionFile, ")"))
	require.NoError(t, err)
	require.NotEqual(t, source, inline)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT bucket_id=$2 AND content_hash=$3 FROM file WHERE id=$1`,
		inline, node.ID, digest[:]).Scan(&persisted))
	require.True(t, persisted)
	assertSends(trace, 23)
	require.Equal(t, 1, trace["OwnerFileSources"].Calls)
	require.Equal(t, 1, trace["DecideAccess"].Calls)
	require.Zero(t, trace["SetProfileMatrixAvatarLocator"].Calls, "packs have no Matrix avatar projection")
	_, full, fullTrace := create(t, f.admin, input("innovation_pack", "Pack beyond capacity"))
	require.Equal(t, []string{"ENTITLEMENT"}, full)
	require.Equal(t, 2, fullTrace["DecideAccess"].Calls)

	hub, hubCodes, hubTrace := create(t, f.member, hubInput("Native list hub", "native-list", list))
	require.Empty(t, hubCodes)
	require.Equal(t, "innovation_hub", hub.EntityType)
	require.Equal(t, "native-list", hub.Subdomain)
	require.True(t, hub.Listed)
	require.Equal(t, "ACCOUNT", hub.SearchVisibility)
	_, full, _ = create(t, f.member, hubInput("Hub beyond capacity", "beyond-hub", visible))
	require.Equal(t, []string{"ENTITLEMENT"}, full)
	override, overrideCodes, overrideTrace := create(t, f.outsider, hubInput("Native visibility hub", "native-visible", visible))
	require.Empty(t, overrideCodes)
	require.NotEqual(t, uuid.Nil, override.ID)
	for id, expected := range map[uuid.UUID]string{hub.ID: `{"type":"list"}`, override.ID: `{"type":"visibility","status_filter":["demo","active"]}`} {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.parent_id=$2 AND a.value=$3::jsonb AND entity_bucket(e.id)=e.id
 FROM entity e JOIN entity_attribute a ON a.entity_id=e.id JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE e.id=$1 AND t.namespace='core' AND t.name='innovation_hub_settings'`, id, account, expected).Scan(&persisted))
		require.True(t, persisted)
	}
	assertSends(hubTrace, 7)
	assertSends(overrideTrace, 8)
	require.Equal(t, 1, hubTrace["DecideAccess"].Calls)
	require.Equal(t, 2, overrideTrace["DecideAccess"].Calls)

	for _, invalid := range []map[string]any{
		hubInput("Invalid subdomain", "UPPER.example", list),
		hubInput("Invalid list filters", "invalid-list", map[string]any{"mode": "LIST", "statusFilter": []string{"DEMO"}}),
		hubInput("Missing status filter", "invalid-status", map[string]any{"mode": "VISIBILITY"}),
		hubInput("Duplicate statuses", "duplicate-status", map[string]any{"mode": "VISIBILITY", "statusFilter": []string{"DEMO", "DEMO"}}),
		hubInput("x", "short-title", list),
	} {
		_, validation, _ := create(t, f.outsider, invalid)
		require.Equal(t, []string{"VALIDATION"}, validation)
	}
	wrongType := input("innovation_pack", "Wrong catalogue type")
	wrongType["type"], wrongType["selection"], wrongType["subdomain"] = "INNOVATION_HUB", list, "wrong-type"
	_, wrongBlueprint, _ := create(t, f.outsider, wrongType)
	require.Equal(t, []string{"VALIDATION"}, wrongBlueprint)
	_, conflict, _ := create(t, f.outsider, hubInput("Duplicate subdomain", "native-list", list))
	require.Equal(t, []string{"CONFLICT"}, conflict)
	wrongParent := input("innovation_pack", "Wrong account")
	wrongParent["account"] = f.space
	_, wrong, _ := create(t, f.admin, wrongParent)
	require.Equal(t, []string{"NOT_FOUND"}, wrong)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM entity WHERE entity_type IN ('innovation_pack','innovation_hub') AND parent_id=$1`, account).Scan(&residue))
	require.Equal(t, 3, residue)
}

func TestUpdateCatalogueThroughPublicGraphQL(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	ctx := t.Context()
	var orgAccount, personal, publicHub, listHub, pack, unrelated uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization(NULL,'Catalogue host',p_created_by=>$1)->>'account_id')::uuid`, f.admin).Scan(&orgAccount))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.admin).Scan(&personal))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph('catalogue-reader','catalogue-reader@example.test','Read','Only','Catalogue reader')->>'user_id')::uuid`).Scan(&unrelated))
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'support'),($2,platform_id(),'content-full-access')`, f.member, f.outsider)
	require.NoError(t, err)
	for _, target := range []struct {
		kind, handle, detail, settings string
		host                           uuid.UUID
		id                             *uuid.UUID
	}{
		{"innovation_hub", "filter-hub", `{"subdomain":"filter-hub","listed":true}`, `{"type":"visibility","status_filter":["demo"]}`, orgAccount, &publicHub},
		{"innovation_hub", "list-hub", `{"subdomain":"list-hub","listed":true}`, `{"type":"list"}`, orgAccount, &listHub},
		{"innovation_pack", "personal-pack", `{"listed":true}`, "", personal, &pack},
	} {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile($1::authz_entity_type,$2,$3,'Original catalogue',
 p_created_by=>$4,p_detail=>$5::jsonb)`, target.kind, target.host, target.handle, f.admin, target.detail).Scan(target.id))
		if target.settings != "" {
			_, err := f.pool.Exec(ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT $1,id,$2::jsonb,$3 FROM attribute_type WHERE namespace='core' AND name='innovation_hub_settings'`, *target.id, target.settings, f.admin)
			require.NoError(t, err)
		}
	}
	const mutation = `mutation($input:UpdateCatalogueInput!){updated:updateCatalogue(input:$input){id
 ... on InnovationPack{about{displayName tagline description} listed searchVisibility}
 ... on InnovationHub{about{displayName tagline description} subdomain listed searchVisibility}}}`
	const query = `query($id:UUID!){updated:node(id:$id){id}}`
	type result struct {
		Data struct {
			Updated struct {
				ID                          uuid.UUID
				Subdomain, SearchVisibility string
				Listed                      bool
				About                       struct{ DisplayName, Tagline, Description string }
			}
		}
		Errors []struct {
			Message    string
			Extensions struct{ Code string }
		}
	}
	call := func(actor uuid.UUID, document string, vars map[string]any) (result, []string, map[string]postPageStatement) {
		t.Helper()
		var got result
		trace := &postPageTrace{statements: make(map[string]postPageStatement)}
		response := f.graphql(t, context.WithValue(ctx, postPageTraceKey{}, trace), actor, document, vars)
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &got))
		codes := make([]string, len(got.Errors))
		for i, failure := range got.Errors {
			codes[i] = failure.Extensions.Code
			t.Logf("catalogue response %s: %s", codes[i], failure.Message)
		}
		return got, codes, trace.statements
	}
	update := func(actor uuid.UUID, id uuid.UUID, fields map[string]any) (result, []string, map[string]postPageStatement) {
		t.Helper()
		fields["id"] = id
		return call(actor, mutation, map[string]any{"input": fields})
	}
	for _, attempt := range []struct {
		actor, target uuid.UUID
		code          string
	}{
		{f.member, pack, "FORBIDDEN"},
		{unrelated, publicHub, "FORBIDDEN"},
		{f.admin, f.space, "NOT_FOUND"},
	} {
		_, codes, _ := update(attempt.actor, attempt.target, map[string]any{"listed": false})
		require.Equal(t, []string{attempt.code}, codes)
	}
	for _, attempt := range []struct{ actor, id uuid.UUID }{{f.admin, pack}, {f.outsider, pack}, {f.member, publicHub}} {
		for _, visibility := range []string{"PUBLIC", "ACCOUNT", "HIDDEN"} {
			got, codes, trace := update(attempt.actor, attempt.id, map[string]any{"listed": false, "searchVisibility": visibility})
			require.Empty(t, codes)
			require.Equal(t, attempt.id, got.Data.Updated.ID)
			require.Equal(t, visibility, got.Data.Updated.SearchVisibility)
			require.False(t, got.Data.Updated.Listed)
			require.Equal(t, 1, trace["DecideAccess"].Calls)
			require.Equal(t, 6, catalogueSQLSends(trace), "%v", trace)
			read, codes, _ := call(unrelated, query, map[string]any{"id": attempt.id})
			require.Empty(t, codes)
			require.Equal(t, attempt.id, read.Data.Updated.ID)
		}
	}
	for _, status := range [][]string{{}, {"ACTIVE", "ACTIVE"}} {
		_, codes, _ := update(f.admin, publicHub, map[string]any{"statusFilter": status})
		require.Equal(t, []string{"VALIDATION"}, codes)
	}
	for _, id := range []uuid.UUID{pack, listHub} {
		_, codes, _ := update(f.admin, id, map[string]any{"statusFilter": []string{"ACTIVE"}})
		require.Equal(t, []string{"VALIDATION"}, codes)
	}
	for _, fields := range []map[string]any{
		{"about": map[string]any{"displayName": "x"}},
		{"about": map[string]any{"facets": []any{map[string]any{"namespace": "core", "name": "innovation_hub_settings", "value": map[string]any{"type": "list"}}}}},
		{"mode": "LIST"},
	} {
		_, codes, _ := update(f.admin, publicHub, fields)
		require.NotEmpty(t, codes)
	}
	statusFilter := []string{"ACTIVE", "ARCHIVED"}
	updated, codes, trace := update(f.member, publicHub, map[string]any{"statusFilter": statusFilter,
		"about": map[string]any{"displayName": "Updated hub display", "tagline": "Initial tagline", "location": map[string]any{"country": "NL"}}})
	require.Empty(t, codes)
	require.Equal(t, "Updated hub display", updated.Data.Updated.About.DisplayName)
	require.Equal(t, "filter-hub", updated.Data.Updated.Subdomain)
	require.Equal(t, "HIDDEN", updated.Data.Updated.SearchVisibility)
	require.Equal(t, 12, catalogueSQLSends(trace), "%v", trace) // the location patch reads the stored location (ProfileLocation)
	const countLocationChanges = `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind=$2`
	var locationChanges int
	require.NoError(t, f.pool.QueryRow(ctx, countLocationChanges, publicHub, app.AboutLocationChanged).Scan(&locationChanges))
	require.Equal(t, 1, locationChanges)

	updated, codes, trace = update(f.member, publicHub, map[string]any{"statusFilter": statusFilter,
		"about": map[string]any{"displayName": "Updated hub display", "tagline": "Updated tagline", "location": map[string]any{"country": "NL"}}})
	require.Empty(t, codes)
	require.Equal(t, "Updated tagline", updated.Data.Updated.About.Tagline)
	require.Equal(t, 10, catalogueSQLSends(trace), "%v", trace) // the unchanged location is read to be compared
	require.NoError(t, f.pool.QueryRow(ctx, countLocationChanges, publicHub, app.AboutLocationChanged).Scan(&locationChanges))
	require.Equal(t, 1, locationChanges)
	_, codes, _ = update(f.member, publicHub, map[string]any{"statusFilter": nil, "listed": true})
	require.Empty(t, codes)
	digest, source := sha256.Sum256([]byte("catalogue update fixture image")), uuid.New()
	_, err = f.pool.Exec(ctx, `WITH body AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,1,true) RETURNING content_hash)
 INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT $3,entity_bucket($4),content_hash,'image/png',1,'catalogue.png','{"format":"image/png","format_version":1,"imageWidth":128,"imageHeight":128}',$4,'attached' FROM body`,
		digest[:], hex.EncodeToString(digest[:]), source, f.member)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE storage_bucket SET quota_bytes=0 WHERE entity_id=$1`, publicHub)
	require.NoError(t, err)
	fileEdit := map[string]any{"statusFilter": []string{"INACTIVE"}, "about": map[string]any{
		"description": "![Image](/api/files/" + source.String() + ")"}}
	failed, codes, _ := update(f.member, publicHub, fileEdit)
	require.Equal(t, []string{"VALIDATION"}, codes)
	require.Equal(t, "QUOTA_EXCEEDED", failed.Errors[0].Message)
	var stored bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.handle='filter-hub' AND e.parent_id=$2 AND h.subdomain='filter-hub' AND h.listed
 AND h.discovery_scope='direct_link' AND p.display_name='Updated hub display' AND p.tagline='Updated tagline' AND p.location->>'country'='NL'
 AND p.description IS NULL AND a.value='{"type":"visibility","status_filter":["active","archived"]}'::jsonb AND a.updated_by=$3
 FROM entity e JOIN innovation_hub h USING(id) JOIN profile p ON p.entity_id=e.id JOIN entity_attribute a ON a.entity_id=e.id
 JOIN attribute_type attr ON attr.id=a.attribute_type_id WHERE e.id=$1 AND attr.name='innovation_hub_settings'`, publicHub, orgAccount, f.member).Scan(&stored))
	require.True(t, stored)
	_, err = f.pool.Exec(ctx, `UPDATE storage_bucket SET quota_bytes=NULL WHERE entity_id=$1`, publicHub)
	require.NoError(t, err)
	updated, codes, trace = update(f.member, publicHub, fileEdit)
	require.Empty(t, codes)
	inline := strings.TrimPrefix(updated.Data.Updated.About.Description, "![Image](/api/files/")
	copyID, err := uuid.Parse(strings.TrimSuffix(inline, ")"))
	require.NoError(t, err)
	require.NotEqual(t, source, copyID)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT bucket_id=$2 AND content_hash=$3 AND owner_entity_id=$2 FROM file WHERE id=$1`,
		copyID, publicHub, digest[:]).Scan(&stored))
	require.True(t, stored)
	require.Equal(t, 14, catalogueSQLSends(trace), "%v", trace)
	require.Equal(t, 1, trace["OwnerFileSources"].Calls)

	_, err = f.pool.Exec(ctx, `UPDATE entity_attribute a SET value='{}' FROM attribute_type t
 WHERE a.entity_id=$1 AND a.attribute_type_id=t.id AND t.namespace='core' AND t.name='innovation_hub_settings'`, publicHub)
	require.NoError(t, err)
	_, codes, _ = update(f.member, publicHub, map[string]any{"statusFilter": []string{"DEMO"}})
	require.Equal(t, []string{"UNAVAILABLE"}, codes)
	_, err = f.pool.Exec(ctx, `DELETE FROM entity_attribute a USING attribute_type t
 WHERE a.entity_id=$1 AND a.attribute_type_id=t.id AND t.namespace='core' AND t.name='innovation_hub_settings'`, publicHub)
	require.NoError(t, err)
	_, codes, _ = update(f.member, publicHub, map[string]any{"statusFilter": []string{"DEMO"}})
	require.Equal(t, []string{"UNAVAILABLE"}, codes)
}

func catalogueSQLSends(trace map[string]postPageStatement) int {
	var sends int
	for name, query := range trace {
		if name != "begin" && name != "commit" && name != "rollback" {
			sends += query.Calls
		}
	}
	return sends
}

type catalogueRetirementTracer struct {
	postPageTracer
	cancelDefaultClear atomic.Bool
	afterDefaultClear  func()
}

type catalogueDefaultClearContextKey struct{}

func (tr *catalogueRetirementTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = tr.postPageTracer.TraceQueryStart(ctx, conn, data)
	if !strings.HasPrefix(data.SQL, "-- name: ClearRetiredTemplateDefaults ") {
		return ctx
	}
	if tr.cancelDefaultClear.Load() {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		return cancelled
	}
	if tr.afterDefaultClear != nil {
		return context.WithValue(ctx, catalogueDefaultClearContextKey{}, tr.afterDefaultClear)
	}
	return ctx
}

func (tr *catalogueRetirementTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	tr.postPageTracer.TraceQueryEnd(ctx, conn, data)
	if after, ok := ctx.Value(catalogueDefaultClearContextKey{}).(func()); ok && data.Err == nil {
		after()
	}
}

type catalogueRetirementFixture struct {
	*documentFixture
	t *testing.T
}

func (f catalogueRetirementFixture) exec(statement string, args ...any) {
	f.t.Helper()
	_, err := f.pool.Exec(f.t.Context(), statement, args...)
	require.NoError(f.t, err)
}

func (f catalogueRetirementFixture) insert(statement string, args ...any) (id uuid.UUID) {
	f.t.Helper()
	require.NoError(f.t, f.pool.QueryRow(f.t.Context(), statement, args...).Scan(&id))
	return id
}

func (f catalogueRetirementFixture) deleteNode(t *testing.T, actor, id uuid.UUID, field string) []string {
	t.Helper()
	query := `mutation($id:UUID!){` + field + `(id:$id){deletedId parent{id}}}`
	var result struct {
		Data map[string]*struct {
			DeletedID uuid.UUID
			Parent    *struct{ ID uuid.UUID }
		}
		Errors []struct{ Extensions struct{ Code string } }
	}
	trace := &postPageTrace{statements: make(map[string]postPageStatement)}
	response := f.graphql(t, context.WithValue(t.Context(), postPageTraceKey{}, trace), actor, query, map[string]any{"id": id})
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	if len(result.Errors) == 0 {
		require.Equal(t, id, result.Data[field].DeletedID)
		t.Logf("%s SQL sends %d", field, catalogueSQLSends(trace.statements))
	}
	codes := make([]string, len(result.Errors))
	for i, failure := range result.Errors {
		codes[i] = failure.Extensions.Code
	}
	return codes
}

func (f catalogueRetirementFixture) makeSpace(parent uuid.UUID, name string) uuid.UUID {
	return f.insert(`SELECT create_space_graph($1,NULL,$3,'{"visibility":"active","parent_rights_policy":"closed",
 "allow_subspaces":true,"allow_callouts":true}',NULL,$2,p_creator_roles=>false)`, parent, f.admin, name)
}

func (f catalogueRetirementFixture) body(kind string, template uuid.UUID) []uuid.UUID {
	f.t.Helper()
	switch kind {
	case "space":
		root := f.makeSpace(template, "Retiring space body")
		child := f.makeSpace(root, "Retiring subspace")
		post := f.insert(`SELECT create_entity_with_profile('post',$1,'retiring-post','Retiring post',p_created_by=>$2,
 p_detail=>'{"content_kind":"text"}')`, child, f.admin)
		return []uuid.UUID{root, child, post}
	case "post":
		return []uuid.UUID{f.insert(`SELECT create_entity_with_profile('post',$1,'template-post','Retiring post body',
 p_created_by=>$2,p_detail=>'{"content_kind":"text"}')`, template, f.admin)}
	case "document":
		return []uuid.UUID{f.insert(`SELECT create_entity_with_profile('document',$1,NULL,'Retiring board',p_created_by=>$2,
 p_detail=>'{"doc_type":"excalidraw","role":"standalone","content_version":1}')`, template, f.admin)}
	case "guidelines", "response_default":
		f.exec(`INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT $1,id,'"Retiring template text"',$2 FROM attribute_type WHERE namespace='core' AND name=$3`, template, f.admin, kind)
	case "classification":
		set := f.insert(`INSERT INTO choice_set(attribute_type_id,owner_entity_id,settings)
 SELECT id,$1,'{"selection":"one"}' FROM attribute_type WHERE namespace='core' AND name='classification' RETURNING id`, template)
		f.exec(`INSERT INTO choice(choice_set_id,value,created_by) VALUES($1,'Retiring classification choice',$2)`, set, f.admin)
	}
	return nil
}

func TestRetireCatalogueAndTemplatesThroughPublicGraphQL(t *testing.T) {
	// Serial: starts its own service containers.
	unsetDocumentOpen(t)
	tracer := &catalogueRetirementTracer{}
	f := catalogueRetirementFixture{documentFixture: newDocumentFixture(t, tracer), t: t}
	ctx := t.Context()
	account := f.insert(`SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.admin)
	plan := f.insert(`INSERT INTO license_plan(name,scope,tier) VALUES('Retirement capacity witness','account','feature') RETURNING id`)
	f.exec(`INSERT INTO plan_entitlement(plan_id,entitlement,quantity)
 VALUES($1,'account-innovation-pack',2),($1,'account-innovation-hub',1)`, plan)
	f.exec(`INSERT INTO plan_assignment(plan_id,target_entity_id,assigned_by) VALUES($1,$2,$3)`, plan, account, f.admin)
	usage := func(target string) int {
		t.Helper()
		var result struct {
			Node struct {
				Account struct {
					Entitlements []struct {
						Name  string
						Usage int
					}
				}
			}
		}
		require.Empty(t, f.call(t, f.admin, `query($id:UUID!){node(id:$id){... on User {account{entitlements{name usage}}}}}`,
			map[string]any{"id": f.admin}, &result))
		for _, entitlement := range result.Node.Account.Entitlements {
			if entitlement.Name == target {
				return entitlement.Usage
			}
		}
		t.Fatalf("no entitlement usage for %s", target)
		return 0
	}

	f.exec(`INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'content-full-access'),($2,platform_id(),'support'),($2,platform_id(),'operations-admin'),
 ($3,$4,'admin') ON CONFLICT DO NOTHING`, f.member, f.outsider, f.admin, f.space)
	f.exec(`INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
 SELECT $1,id,false,false,false FROM attribute_type WHERE kind='notification' AND namespace='core' AND name='template_defaults_cleared'`, f.admin)
	kindOf := func(id uuid.UUID) (kind string) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT entity_type FROM entity WHERE id=$1`, id).Scan(&kind))
		return kind
	}
	createPack := func(handle string) uuid.UUID {
		return f.insert(`SELECT create_entity_with_profile('innovation_pack',$1,$3,$3,p_created_by=>$2,
 p_detail=>' {"listed":true,"discovery_scope":"public"}')`, account, f.admin, handle)
	}
	makeTemplate := func(kind string, pack uuid.UUID) uuid.UUID {
		return f.insert(`INSERT INTO template(id,kind) SELECT create_entity_with_profile('template',$1,$2,'Retirement fixture',
 p_created_by=>$3),$4::authz_entity_kind RETURNING id`, pack, "retiring-"+strings.ReplaceAll(kind, "_", "-"), f.admin, kind)
	}
	kinds := []string{"space", "post", "document", "response_default", "guidelines", "classification"}
	const preflight = `query($id:UUID!){deletePreflight(id:$id){allowed blockers{kind}}}`
	readPreflight := func(t *testing.T, id uuid.UUID) (bool, []struct{ Kind string }) {
		t.Helper()
		var result struct {
			DeletePreflight struct {
				Allowed  bool
				Blockers []struct{ Kind string }
			}
		}
		require.Empty(t, f.call(t, f.admin, preflight, map[string]any{"id": id}, &result))
		return result.DeletePreflight.Allowed, result.DeletePreflight.Blockers
	}
	f.makeSpace(f.space, "Live child in the normal preflight")
	allowed, liveBlockers := readPreflight(t, f.space)
	require.False(t, allowed)
	require.Equal(t, []struct{ Kind string }{{"CHILD_SPACES"}}, liveBlockers)
	addStageDefault := func(scope, target uuid.UUID, name string) uuid.UUID {
		f.exec(`INSERT INTO choice_set(owner_entity_id,attribute_type_id)
 SELECT $1,id FROM attribute_type WHERE namespace='core' AND name='stage' ON CONFLICT DO NOTHING`, scope)
		set := f.insert(`SELECT c.id FROM choice_set c JOIN attribute_type a ON c.attribute_type_id=a.id
 WHERE a.namespace='core' AND a.name='stage' AND c.owner_entity_id=$1`, scope)
		return f.insert(`WITH c AS (INSERT INTO choice(choice_set_id,value,created_by) VALUES($1,$2,$3) RETURNING id)
 INSERT INTO stage_template_default(stage_id,template_id) SELECT id,$4 FROM c RETURNING stage_id`, set, name, f.admin, target)
	}
	for _, cascade := range []bool{false, true} {
		pack := createPack(fmt.Sprintf("retire-pack-%t", cascade))
		templates, owned := map[string]uuid.UUID{}, map[string][]uuid.UUID{}
		var retired []uuid.UUID
		for _, kind := range kinds {
			template := makeTemplate(kind, pack)
			templates[kind] = template
			owned[kind] = append(f.body(kind, template), template)
			retired = append(retired, owned[kind]...)
		}
		allowed, blockers := readPreflight(t, templates["space"])
		require.True(t, allowed)
		require.Empty(t, blockers, "an owned authoring body is not a live child-space blocker")
		space, post := templates["space"], templates["post"]
		f.exec(`UPDATE template SET settings='{"level":0}' WHERE id=$1`, space)
		// Use the existing live root for the first stage notice, and a template body's own stage for the second.
		stage := addStageDefault(f.space, post, fmt.Sprintf("Live stage %t", cascade))
		other := addStageDefault(f.space, post, fmt.Sprintf("Another stage %t", cascade))
		secondStage := addStageDefault(owned["space"][0], post, "Authored stage")
		f.exec(`INSERT INTO template_default(owner_entity_id,slot,template_id) VALUES(platform_id(),'space_l0',$1)
 ON CONFLICT (owner_entity_id,slot) DO UPDATE SET template_id=excluded.template_id`, space)
		f.exec(`UPDATE space SET origin_template_id=$2 WHERE id=$1`, f.space, space)
		f.exec(`UPDATE post SET origin_template_id=$2 WHERE id=$1`, f.officePost, post)
		file, digest := uuid.New(), sha256.Sum256([]byte("catalogue retirement witness "+pack.String()))
		f.exec(`INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,1,true)`, digest[:], hex.EncodeToString(digest[:]))
		f.exec(`INSERT INTO file(id,bucket_id,owner_entity_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 VALUES($1,$2,$2,$3,'image/png',1,'retired.png','{"format":"image/png","format_version":1,"imageWidth":128,"imageHeight":128}',$4,'attached')`,
			file, owned["document"][0], digest[:], f.admin)
		if cascade {
			require.Equal(t, 2, usage("account-innovation-pack"))
			t.Run("deleteCatalogue/pack", func(t *testing.T) {
				require.Equal(t, []string{"FORBIDDEN"}, f.deleteNode(t, f.outsider, pack, "deleteCatalogue"))
				require.Equal(t, "innovation_pack", kindOf(pack))
				require.Empty(t, f.deleteNode(t, f.member, pack, "deleteCatalogue"))
				for _, id := range append(retired, pack) {
					require.Equal(t, "tombstone", kindOf(id))
				}
			})
			require.Equal(t, 1, usage("account-innovation-pack"))
		} else {
			// Retire POST first so its default bindings in both spaces are still live when it goes.
			for _, kind := range []string{"post", "space", "document", "response_default", "guidelines", "classification"} {
				t.Run("deleteTemplate/"+kind, func(t *testing.T) {
					require.Equal(t, []string{"FORBIDDEN"}, f.deleteNode(t, f.outsider, templates[kind], "deleteTemplate"))
					require.Equal(t, []string{"FORBIDDEN"}, f.deleteNode(t, entity.AnonymousActorID, templates[kind], "deleteTemplate"))
					require.Equal(t, "template", kindOf(templates[kind]), "a refused delete leaves the template")
					require.Empty(t, f.deleteNode(t, f.admin, templates[kind], "deleteTemplate"))
					for _, id := range owned[kind] {
						require.Equal(t, "tombstone", kindOf(id))
					}
				})
			}
			require.Equal(t, "innovation_pack", kindOf(pack))
		}
		still := func(statement string, args ...any) (result bool) {
			t.Helper()
			require.NoError(t, f.pool.QueryRow(ctx, statement, args...).Scan(&result))
			return result
		}
		require.True(t, still(`SELECT NOT EXISTS(SELECT FROM template_default WHERE template_id=$1)
 AND NOT EXISTS(SELECT FROM stage_template_default WHERE stage_id=ANY($2::uuid[]))`, space, []uuid.UUID{stage, other, secondStage}))
		require.True(t, still(`SELECT (SELECT origin_template_id=$1 FROM space WHERE id=$2)
 AND (SELECT origin_template_id=$3 FROM post WHERE id=$4)`, space, f.space, post, f.officePost))
		require.True(t, still(`SELECT NOT EXISTS(SELECT FROM file WHERE id=$1) AND EXISTS(SELECT FROM blob WHERE content_hash=$2)`, file, digest[:]))
		require.True(t, still(`SELECT NOT EXISTS(SELECT FROM choice_set WHERE owner_entity_id=ANY($1::uuid[]))`, retired))
		var factCount, auditCount int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='template.defaults_cleared.v1'
 AND payload->>'template_id'=ANY($1::text[])`, []string{space.String(), post.String()}).Scan(&factCount))
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE action='template_defaults_cleared'
 AND payload->>'template_id'=ANY($1::text[])`, []string{space.String(), post.String()}).Scan(&auditCount))
		require.Equal(t, 3, factCount)
		require.Equal(t, factCount, auditCount)
		checks := []struct {
			scope, template uuid.UUID
			slots           []string
			stages          []uuid.UUID
		}{
			{entity.PlatformID, space, []string{"space_l0"}, []uuid.UUID{}},
			{f.space, post, []string{}, []uuid.UUID{stage, other}},
			{owned["space"][0], post, []string{}, []uuid.UUID{secondStage}},
		}
		for _, check := range checks {
			var payload []byte
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload FROM outbox WHERE kind='template.defaults_cleared.v1'
 AND aggregate_id=$1 AND payload->>'template_id'=$2`, check.scope, check.template.String()).Scan(&payload))
			var fact struct {
				Slots       []string    `json:"cleared_slots"`
				Stages      []uuid.UUID `json:"cleared_stage_ids"`
				Refs        struct{ Actors, Subjects []uuid.UUID }
				Attribution struct{ Effective uuid.UUID }
			}
			require.NoError(t, json.Unmarshal(payload, &fact))
			actor := f.admin
			if cascade {
				actor = f.member
			}
			require.Equal(t, check.slots, fact.Slots)
			require.Equal(t, check.stages, fact.Stages)
			require.Equal(t, []uuid.UUID{check.scope, check.template}, fact.Refs.Subjects)
			require.Equal(t, []uuid.UUID{actor}, fact.Refs.Actors)
			require.Equal(t, actor, fact.Attribution.Effective)
		}
	}

	t.Run("default clear, audit or outbox failure rolls the retirement back", func(t *testing.T) {
		pack := createPack("rollback-retirement-pack")
		template := makeTemplate("space", pack)
		owned := f.body("space", template)
		f.exec(`UPDATE template SET settings='{"level":0}' WHERE id=$1`, template)
		f.exec(`INSERT INTO template_default(owner_entity_id,slot,template_id) VALUES(platform_id(),'space_l0',$1)`, template)
		tracer.cancelDefaultClear.Store(true)
		require.NotEmpty(t, f.deleteNode(t, f.admin, template, "deleteTemplate"))
		tracer.cancelDefaultClear.Store(false)
		for _, fail := range []struct{ table, guard string }{
			{"audit_entry", "action <> 'template_defaults_cleared'"},
			{"outbox", "kind <> 'template.defaults_cleared.v1'"},
		} {
			f.exec(fmt.Sprintf(`ALTER TABLE %s ADD CONSTRAINT fixture_template_notice_fault
 CHECK (%s OR payload->>'template_id' IS DISTINCT FROM '%s')`, fail.table, fail.guard, template))
			require.NotEmpty(t, f.deleteNode(t, f.admin, template, "deleteTemplate"))
			require.Equal(t, "template", kindOf(template))
			require.Equal(t, "space", kindOf(owned[0]))
			var state bool
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM template_default WHERE template_id=$1)
 AND NOT EXISTS(SELECT FROM outbox WHERE kind='template.defaults_cleared.v1' AND payload->>'template_id'=$2)
 AND NOT EXISTS(SELECT FROM audit_entry WHERE action='template_defaults_cleared' AND payload->>'template_id'=$2)`,
				template, template.String()).Scan(&state))
			require.True(t, state)
			f.exec("ALTER TABLE " + fail.table + " DROP CONSTRAINT fixture_template_notice_fault")
		}
	})

	hub := f.insert(`SELECT create_entity_with_profile('innovation_hub',$1,'retire-hub','Retiring hub',p_created_by=>$2,
 p_detail=>'{"subdomain":"retire-hub","listed":true,"discovery_scope":"public"}')`, account, f.admin)
	f.exec(`INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order) VALUES($1,$2,'item',0)`, hub, f.space)
	require.Equal(t, 1, usage("account-innovation-hub"))
	require.Equal(t, []string{"FORBIDDEN"}, f.deleteNode(t, entity.AnonymousActorID, hub, "deleteCatalogue"))
	require.Equal(t, []string{"NOT_FOUND"}, f.deleteNode(t, f.member, hub, "deleteTemplate"))
	require.Empty(t, f.deleteNode(t, f.member, hub, "deleteCatalogue"))
	require.Equal(t, "tombstone", kindOf(hub))
	var hubAudit int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry
 WHERE subject_id=$1 AND action='deleteInnovationHub' AND initiator_id=$2`, hub, f.member).Scan(&hubAudit))
	require.Equal(t, 1, hubAudit)
	require.Equal(t, "space", kindOf(f.space))
	require.Zero(t, usage("account-innovation-hub"))
	ownerHub := f.insert(`SELECT create_entity_with_profile('innovation_hub',$1,'retire-owner-hub','Retiring owner hub',p_created_by=>$2,
 p_detail=>'{"subdomain":"retire-owner-hub","listed":true,"discovery_scope":"public"}')`, account, f.admin)
	require.Empty(t, f.deleteNode(t, f.admin, ownerHub, "deleteCatalogue"))
	require.Equal(t, "tombstone", kindOf(ownerHub))
	require.Zero(t, usage("account-innovation-hub"))
	require.Equal(t, []string{"NOT_FOUND"}, f.deleteNode(t, f.admin, uuid.New(), "deleteCatalogue"))

	outbox := f.services.outbox
	outbox.bindings = nil
	for _, binding := range f.services.outbox.bindings {
		if binding.Kind == "template.defaults_cleared.v1" {
			outbox.bindings = append(outbox.bindings, binding)
		}
	}
	require.Len(t, outbox.bindings, 1)
	require.NoError(t, serveWithOutbox(ctx, f.store, outbox, testBroker(t, runtimeStartupNATS(t)), zap.NewNop(), func(ctx context.Context) error {
		require.Eventually(t, func() bool {
			var complete int
			err := f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='template.defaults_cleared.v1'
 AND notification_intake_complete`).Scan(&complete)
			return err == nil && complete == 6
		}, 8*time.Second, 25*time.Millisecond)
		inbox := func(actor uuid.UUID) string {
			t.Helper()
			var data json.RawMessage
			require.Empty(t, f.call(t, actor, `{notifications{edges{node{type payload}}}}`, nil, &data))
			return string(data)
		}
		spaceNotice, platformNotice := inbox(f.admin), inbox(f.member)
		require.Equal(t, 2, strings.Count(spaceNotice, `"type":"template_defaults_cleared"`))
		require.Equal(t, 2, strings.Count(platformNotice, `"type":"template_defaults_cleared"`))
		require.Contains(t, spaceNotice, f.space.String())
		require.Contains(t, platformNotice, `"cleared_slots":["space_l0"]`)
		require.JSONEq(t, `{"notifications":{"edges":[]}}`, inbox(f.outsider))
		var delivery int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE purpose='template_defaults_cleared'`).Scan(&delivery))
		require.Zero(t, delivery)
		return nil
	}))
}

func TestRetireTemplateRejectsInterleavedStageDefault(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	tracer := &catalogueRetirementTracer{}
	f := catalogueRetirementFixture{documentFixture: newDocumentFixture(t, tracer), t: t}
	ctx := t.Context()
	account := f.insert(`SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.admin)
	pack := f.insert(`SELECT create_entity_with_profile('innovation_pack',$1,'interleaved-pack','Interleaved pack',
 p_created_by=>$2,p_detail=>'{"listed":true,"discovery_scope":"public"}')`, account, f.admin)
	template := f.insert(`INSERT INTO template(id,kind)
 SELECT create_entity_with_profile('template',$1,'interleaved-template','Interleaved template',p_created_by=>$2),'post'
 RETURNING id`, pack, f.admin)
	body := f.body("post", template)[0]
	f.exec(`INSERT INTO choice_set(owner_entity_id,attribute_type_id)
 SELECT $1,id FROM attribute_type WHERE namespace='core' AND name='stage' ON CONFLICT DO NOTHING`, f.space)
	stage := f.insert(`INSERT INTO choice(choice_set_id,value,created_by)
 SELECT c.id,'Interleaved stage',$2 FROM choice_set c JOIN attribute_type a ON c.attribute_type_id=a.id
 WHERE a.namespace='core' AND a.name='stage' AND c.owner_entity_id=$1 RETURNING id`, f.space, f.admin)
	cfg, err := documentTestConfig(t)
	require.NoError(t, err)
	secondStore := postgres.NewStore(pgscope.New(f.pool), cfg.Policy)
	bind := app.SpaceWriteService{Tx: secondStore}
	var bindErr error
	bound := false
	tracer.afterDefaultClear = func() {
		bound = true
		operator := app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin})
		bindErr = bind.SetTemplateDefault(operator, f.space, "stage", &stage, &template)
	}
	refusal := f.deleteNode(t, f.admin, template, "deleteTemplate")
	tracer.afterDefaultClear = nil
	require.True(t, bound, "the second writer committed after the explicit clear")
	require.NoError(t, bindErr)
	require.Equal(t, []string{"CONFLICT"}, refusal)
	t.Log("late stage bind committed; retirement refused with CONFLICT")
	check := func(expectedBinding bool, expectedFacts int, entityType, bodyType string) {
		t.Helper()
		var hasBinding bool
		var facts, audits int
		var rootKind, bodyKind string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT
 EXISTS(SELECT FROM stage_template_default WHERE stage_id=$1 AND template_id=$2),
 (SELECT count(*) FROM outbox WHERE kind='template.defaults_cleared.v1' AND payload->>'template_id'=$3),
 (SELECT count(*) FROM audit_entry WHERE action='template_defaults_cleared' AND payload->>'template_id'=$3),
 (SELECT entity_type FROM entity WHERE id=$2), (SELECT entity_type FROM entity WHERE id=$4)`,
			stage, template, template.String(), body).Scan(&hasBinding, &facts, &audits, &rootKind, &bodyKind))
		require.Equal(t, expectedBinding, hasBinding)
		require.Equal(t, expectedFacts, facts)
		require.Equal(t, expectedFacts, audits)
		require.Equal(t, entityType, rootKind)
		require.Equal(t, bodyType, bodyKind)
	}
	check(true, 0, "template", "post")
	require.Empty(t, f.deleteNode(t, f.admin, template, "deleteTemplate"))
	check(false, 1, "tombstone", "tombstone")
}
