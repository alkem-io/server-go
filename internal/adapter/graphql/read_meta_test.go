package graphql_test

import (
	"crypto/sha256"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
)

// ReadMeta: a node read carries its type's FULL meta whatever the request selects: the profile core and
// every extension row the type configures, present with a null value when the entity has none, each under its declared
// tier (an undeclared tier needs READ); a denied extension is absent.
func TestReadMetaCarriesEveryConfiguredExtensionUnderItsTier(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE profile SET location='{"city":"Delft","country":"NL"}',tagline='Learn together',description='About us' WHERE entity_id=$1`, []any{f.space}},
		// the registry's tiers map onto the stored keys: with its own location.lat entry gone, a user's stored lat takes
		// location.geoLocation.latitude's tier (declared READ here). The stored lng retains its seeded READ_META tier.
		{`UPDATE entity_type_config SET read_field_privileges=ARRAY(SELECT ROW(r.field,CASE WHEN r.field='location.geoLocation.latitude'
		 THEN 'READ'::authz_privilege ELSE r.privilege END)::authz_read_field_privilege FROM unnest(read_field_privileges) r
		 WHERE r.field<>'location.lat') WHERE entity_type='user'`, nil},
		// a stored image field at a non-base tier: a user's avatar alt READ_USER_PII
		{`UPDATE entity_type_config SET read_field_privileges=ARRAY(SELECT r FROM unnest(read_field_privileges) r WHERE r.field<>'avatar.alt')
		 ||ROW('avatar.alt','READ_USER_PII')::authz_read_field_privilege WHERE entity_type='user'`, nil},
		{`INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
		 SELECT $1,t.id,'{"why":"To learn","who":"Everyone"}',$2 FROM attribute_type t WHERE t.namespace='core' AND t.name='purpose'`, []any{f.space, f.admin}},
		{`INSERT INTO link(owner_entity_id,role,uri,sort_order) SELECT $1,t.id,'https://example.test/'||t.name,v.o
		 FROM (VALUES('reference',2),('website',1)) v(n,o) JOIN attribute_type t ON t.namespace='core.link_role' AND t.name=v.n`, []any{f.space}},
	} {
		_, err := f.pool.Exec(ctx, step.sql, step.args...)
		require.NoError(t, err, step.sql)
	}
	var set, picked uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice_set(attribute_type_id,owner_entity_id,name,settings)
	 SELECT t.id,$1,'phase','{"display_label":"Phase","selection":"one","visible":true,"order":0}'
	 FROM attribute_type t WHERE t.namespace='core' AND t.name='classification' RETURNING id`, f.space).Scan(&set))
	_, err := f.pool.Exec(ctx, `INSERT INTO choice(choice_set_id,value,sort_order) VALUES($1,'Explore',0)`, set)
	require.NoError(t, err)
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice(choice_set_id,value,sort_order) VALUES($1,'Build',1) RETURNING id`, set).Scan(&picked))
	_, err = f.pool.Exec(ctx, `INSERT INTO label(entity_id,value_id) VALUES($1,$2)`, f.space, picked)
	require.NoError(t, err)

	// Shared extension tiers apply unless the Space face declares its own tier.
	tiers := map[string]string{}
	rows, err := f.pool.Query(ctx, `SELECT t.namespace||'.'||t.name,
	 CASE WHEN t.namespace='core.link_role' AND t.name IN ('bsky','cta','github','guidelines','item','linkedin','reference','website')
	      OR t.namespace='core' AND t.name='classification'
	      THEN 'READ_META' ELSE COALESCE(t.read_privilege::text,'READ') END FROM attribute_type t
	 WHERE t.kind IN ('section','choice_set','link_role') AND (cardinality(t.allowed_entity_types)=0 OR 'space'=ANY(t.allowed_entity_types))
	  AND (t.kind<>'link_role' OR (t.link_behavior).user_visible)`)
	require.NoError(t, err)
	for rows.Next() {
		var name, tier string
		require.NoError(t, rows.Scan(&name, &tier))
		tiers[name] = tier
	}
	require.NotEmpty(t, tiers)

	store := postgres.NewStore(pgscope.New(f.pool), deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	boot := &app.BootService{Reader: &app.SubtreeService{Repository: store, Faces: store, Accounts: store}, Repository: store}
	readAs := func(actor app.ActorContext, id uuid.UUID, fields ...string) *app.NodeHeader {
		t.Helper()
		header, _, err := boot.Node(app.WithActor(ctx, actor), id, app.SpaceSelection{Fields: fields, ActorFields: fields})
		require.NoError(t, err)
		require.NotNil(t, header)
		return header
	}
	// A request for all About parts carries every facet its tier allows.
	read := func(actor app.ActorContext, id uuid.UUID) *app.NodeHeader {
		t.Helper()
		return readAs(actor, id, "about", "displayName", "description", "tagline", "location", "facets")
	}
	served := func(v any) any { // what GraphQL emits for a typed value
		encoded, err := json.Marshal(v)
		require.NoError(t, err)
		var out any
		require.NoError(t, json.Unmarshal(encoded, &out))
		return out
	}
	meta := func(h *app.NodeHeader) map[string]any {
		out := map[string]any{}
		require.NotNil(t, h.Details.Meta)
		for _, f := range extensionFacets(h.Details.Meta.Facets) {
			out[f.Namespace+"."+f.Name] = served(f.Value)
		}
		return out
	}
	expect := func(privileges ...string) []string {
		var names []string
		for name, tier := range tiers {
			for _, p := range privileges {
				if tier == p {
					names = append(names, name)
				}
			}
		}
		return names
	}

	for _, who := range []struct {
		name  string
		actor app.ActorContext
	}{{"admin", app.ActorContext{Requester: f.admin, Effective: f.admin}}, {"member", app.ActorContext{Requester: f.member, Effective: f.member}}} {
		got := meta(read(who.actor, f.space))
		require.ElementsMatch(t, expect("READ", "READ_META"), keys(got), who.name+": every configured extension, present")
		require.Equal(t, map[string]any{"why": "To learn", "who": "Everyone"}, got["core.purpose"], who.name)
		for _, facet := range read(who.actor, f.space).Details.Meta.Facets {
			if facet.Name == "purpose" {
				typ := reflect.TypeOf(facet.Value)
				require.True(t, typ.Kind() == reflect.Pointer && typ.Elem().Kind() == reflect.Struct, "scanned into its declared type, not left as JSON")
			}
		}
		require.Nil(t, got["core.guidelines"], who.name+": configured, none stored: null")
		links := got["core.link_role.website"].([]any)
		require.Equal(t, "https://example.test/website", links[0].(map[string]any)["uri"])
		require.Nil(t, got["core.link_role.github"], who.name)
		sets := got["core.classification"].([]any)
		choiceSet := sets[0].(map[string]any)["choiceSet"].(map[string]any) // {choiceSet: ChoiceSetRef, selected}
		require.Equal(t, set.String(), choiceSet["id"])
		require.Equal(t, []any{picked.String()}, sets[0].(map[string]any)["selected"])
		require.Len(t, choiceSet["values"], 2)
		h := read(who.actor, f.space)
		location := served(h.Details.Meta.Location).(map[string]any)
		require.Equal(t, "Delft", location["city"], who.name+": location stored under the declared keys")
		require.Equal(t, "NL", location["country"], who.name)
	}
	empty := meta(read(app.ActorContext{Requester: f.admin, Effective: f.admin}, f.first))
	require.Contains(t, empty, "core.purpose")
	require.Nil(t, empty["core.purpose"], "a configured section without a row is null")

	unrequested := readAs(app.ActorContext{Requester: f.admin, Effective: f.admin}, f.space, "id", "url")
	require.Nil(t, unrequested.Details.Meta, "a read that selects no meta loads none")

	// the standalone ReadMeta(ids): the same statement and the same typed projection, the obligatory profile with it
	standalone, err := boot.Reader.ReadMeta(app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin}), []uuid.UUID{f.space, f.first}, []string{"displayName", "tagline", "description", "location", "facets"})
	require.NoError(t, err)
	tree := read(app.ActorContext{Requester: f.admin, Effective: f.admin}, f.space)
	require.Equal(t, served(tree.Details.Meta), served(standalone[f.space]))
	require.Equal(t, *tree.DisplayName, *standalone[f.space].DisplayName)
	require.Equal(t, "Learn together", *standalone[f.space].Tagline)
	require.Equal(t, "About us", *standalone[f.space].Description)
	require.Equal(t, "Delft", served(standalone[f.space].Location).(map[string]any)["city"])
	require.Contains(t, standalone, f.first)

	// a user's street address is READ_USER_SETTINGS and the email READ_USER_PII: a READ_META reader gets neither; the
	// location as the importer stores it (cmd/importer/about/profiles_write.sql:3-5: the coordinates as top-level lat, lng)
	_, err = f.pool.Exec(ctx, `UPDATE profile SET location='{"city":"Delft","country":"NL","addressLine1":"Main street 1","lat":52.01,"lng":4.36}'
	 WHERE entity_id=$1`, f.member)
	require.NoError(t, err)
	for _, who := range []struct {
		actor   app.ActorContext
		private bool
	}{{app.ActorContext{Requester: f.stranger, Effective: f.stranger}, false}, {app.ActorContext{Requester: f.member, Effective: f.member}, true}} {
		user := readAs(who.actor, f.member, "about", "displayName", "email", "location")
		location := served(user.Details.Meta.Location).(map[string]any)
		require.Equal(t, "Delft", location["city"])
		_, address := location["addressLine1"]
		require.Equal(t, who.private, address, "the street address only for a holder of its tier")
		require.Equal(t, who.private, user.Details.Actor.Identity.Email != nil, "the email only for a holder of its tier")
		// The READ holder gets the lat via the alias and the lng via its seeded READ_META tier.
		require.True(t, user.Has("READ"))
		require.Equal(t, 52.01, location["lat"])
		require.Equal(t, 4.36, location["lng"])
		require.NotContains(t, location, "geoLocation")
	}
	// the user's stored avatar: its alt by its declared READ_USER_PII, from the full meta alone (no image leaf selected)
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1::text,true),set_config('app.requester',$1::text,true)`, f.member)
	require.NoError(t, err)
	hash := sha256.Sum256([]byte("avatar " + f.member.String()))
	_, err = tx.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,gen_random_uuid()::text,4,true)`, hash[:])
	require.NoError(t, err)
	var avatar uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
	 VALUES(entity_bucket($1),$2,'image/png',4,'avatar.png',$1,'{"format":"png","format_version":1}') RETURNING id`, f.member, hash[:]).Scan(&avatar))
	_, err = tx.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.member, avatar)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE profile SET avatar_file_id=$2,avatar_alt='Ann smiling' WHERE entity_id=$1`, f.member, avatar)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	self := readAs(app.ActorContext{Requester: f.member, Effective: f.member}, f.member, "about", "facets")
	image := func(meta *app.Meta) map[string]any {
		for _, f := range meta.Facets {
			if f.Namespace == "profile" && f.Name == "avatar" {
				return served(f.Value).(map[string]any)
			}
		}
		return nil
	}
	require.Equal(t, avatar.String(), image(self.Details.Meta)["file_id"])
	require.Equal(t, "Ann smiling", image(self.Details.Meta)["alt"])
	stranger := readAs(app.ActorContext{Requester: f.stranger, Effective: f.stranger}, f.member, "about", "facets")
	require.NotContains(t, image(stranger.Details.Meta), "alt", "the alt requires its own tier")
	// the standalone ReadMeta of the user's own id: its actor face, as the tree reads it
	own, err := boot.Reader.ReadMeta(app.WithActor(ctx, app.ActorContext{Requester: f.member, Effective: f.member}), []uuid.UUID{f.member, f.space}, []string{"facets"})
	require.NoError(t, err)
	require.Equal(t, served(self.Details.Meta), served(own[f.member]))
	require.Contains(t, own, f.member)
	require.Contains(t, own, f.space)

	face := readAs(app.ActorContext{Anonymous: true}, f.member, "about", "displayName", "location")
	require.False(t, face.Has("READ"), "the face reader holds READ_META only")
	location := served(face.Details.Meta.Location).(map[string]any)
	require.Equal(t, map[string]any{"city": "Delft", "country": "NL", "lng": 4.36}, location, "a READ lat never reaches a READ_META reader")

	anonymous := read(app.ActorContext{Anonymous: true}, f.space)
	require.ElementsMatch(t, expect("READ_META"), keys(meta(anonymous)), "a face reader holds READ_META only: the READ extensions are absent")
}

// registeredStore is a store with the startup declarations installed, as core builds it: ReadMeta's definitions come with
// the registry, so a store serving About reads needs them.
func registeredStore(t *testing.T, source *pgscope.Source) *postgres.Store {
	t.Helper()
	policy := deploymentconfig.DefaultCorePolicy()
	policy.Identity.OIDCProviders = []string{"github", "partner-SSO"}
	store := postgres.NewStore(source, policy)
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	return store
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func extensionFacets(facets []app.MetaFacet) []app.MetaFacet {
	return slices.DeleteFunc(slices.Clone(facets), func(f app.MetaFacet) bool { return f.Namespace == "profile" })
}
