package graphql_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

const packFaceFields = `id url tags links { uri title } templateCount about { displayName tagline description }
 host { id url about { displayName } } can { update }`

const packFaceLibrary = `query { library(filter: { itemType: INNOVATION_PACK }, first: 20) {
 edges { node { ... on InnovationPack { ` + packFaceFields + ` } } } } }`

const packFaceNode = `query($id: UUID!) { node(id: $id) { ... on InnovationPack { ` + packFaceFields + ` } } }`

type packFace struct {
	ID            uuid.UUID
	URL           *string
	Tags          []string
	Links         []struct{ URI, Title string }
	TemplateCount int
	About         struct{ DisplayName, Tagline, Description *string }
	Host          *struct {
		ID    uuid.UUID
		URL   *string
		About struct{ DisplayName string }
	}
	Can struct{ Update bool }
}

// A pack's url, profile, tags, host (the owner of its hosting account,
// as a pack template's provider: its face under its own READ or the caller's own identity), the count of its templates the
// viewer may READ (classification included, the same set templates(scope) lists) and can.update (its UPDATE
// verdict), for an anonymous, a signed-in and the owning viewer, over the library page and node(id), and a template deep link
// resolving under its pack. The page's packs take one pack-face read and one read of their hosts' faces however many packs
// it holds, and none when neither field is selected; an unlisted pack is read directly but never listed, an unknown id is null.
func TestInnovationPackFaceOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(t.Context(), statement, args...)
		require.NoError(t, err)
	}
	exec(`UPDATE profile SET tagline='Pack tagline',description='Pack description' WHERE entity_id=$1`, f.listed)
	dateAndTag(t, f, f.listed, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), "Alpha", "Beta")
	template := func(pack uuid.UUID, kind string) {
		t.Helper()
		exec(`WITH e AS (SELECT create_entity_with_profile('template',$1,$2,'Pack template',NULL,NULL,$3) AS id)
		 INSERT INTO template(id,kind) SELECT id,$4 FROM e`, pack, "tpl-"+uuid.NewString(), f.owner.Requester, kind)
	}
	template(f.listed, "post")
	template(f.listed, "classification") // with the fixture's space template: three
	var handle, templateHandle string
	var other uuid.UUID // a second listed public pack, on the stranger's account, with one template
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT p.handle,t.handle FROM entity p,entity t WHERE p.id=$1 AND t.id=$2`,
		f.listed, f.packTemplate).Scan(&handle, &templateHandle))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_entity_with_profile('innovation_pack',a.id,$2,'Stranger pack',NULL,NULL,$1)
	 FROM entity a WHERE a.parent_id=$1 AND a.entity_type='account'`, f.stranger.Requester, "pack-"+uuid.NewString()).Scan(&other))
	exec(`INSERT INTO innovation_pack(id,listed,discovery_scope) VALUES($1,true,'public')`, other)
	template(other, "guidelines")
	exec(`INSERT INTO link(owner_entity_id,role,uri,title,created_by) SELECT $1,a.id,'https://example.test/pack','Pack reference',$2
	 FROM attribute_type a WHERE a.namespace='core.link_role' AND a.name='reference'`, f.listed, f.owner.Requester)

	read := func(actor app.ActorContext, query string, variables map[string]any) (map[string]json.RawMessage, int) {
		t.Helper()
		answer := f.request(t, actor, query, variables)
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		require.LessOrEqual(t, answer.Extensions.SQLQueries, testkit.Budget(t, query).MaxSQL)
		return answer.Data, answer.Extensions.SQLQueries
	}
	library := func(actor app.ActorContext) (map[uuid.UUID]packFace, int) {
		t.Helper()
		data, statements := read(actor, packFaceLibrary, nil)
		var page struct{ Edges []struct{ Node packFace } }
		require.NoError(t, json.Unmarshal(data["library"], &page))
		faces := map[uuid.UUID]packFace{}
		for _, edge := range page.Edges {
			faces[edge.Node.ID] = edge.Node
		}
		return faces, statements
	}
	node := func(actor app.ActorContext, id uuid.UUID) (packFace, int) {
		t.Helper()
		data, statements := read(actor, packFaceNode, map[string]any{"id": id})
		var face packFace
		require.NoError(t, json.Unmarshal(data["node"], &face))
		return face, statements
	}
	for name, viewer := range map[string]app.ActorContext{"anonymous": {Anonymous: true}, "stranger": f.stranger, "owner": f.owner} {
		faces, statements := library(viewer)
		require.Equal(t, 4, statements, name) // bind, pack list, page with the pack faces, host faces
		require.Len(t, faces, 2, name)        // the unlisted pack is not listed
		listed := faces[f.listed]
		direct, statements := node(viewer, f.listed)
		require.Equal(t, 3, statements, name) // bind, page with the pack faces, host faces
		require.Equal(t, listed, direct, name)
		require.Equal(t, "/innovation-packs/"+handle, *listed.URL, name)
		require.Equal(t, []string{"Alpha", "Beta"}, listed.Tags, name)
		require.Equal(t, []struct{ URI, Title string }{{"https://example.test/pack", "Pack reference"}}, listed.Links, name) // at READ
		require.Equal(t, 3, listed.TemplateCount, name)
		require.Equal(t, 1, faces[other].TemplateCount, name)
		require.Equal(t, "Pack tagline", *listed.About.Tagline, name)
		require.Equal(t, "Pack description", *listed.About.Description, name)
		require.Equal(t, name == "owner", listed.Can.Update, name)
		require.Equal(t, name == "stranger", faces[other].Can.Update, name)
		// a user host's face card at READ_META, a visitor included (legacy showed the provider)
		require.Equal(t, f.owner.Requester, listed.Host.ID, name)
		require.Equal(t, "Template owner", listed.Host.About.DisplayName, name)
		require.NotNil(t, listed.Host.URL, name)
		require.Equal(t, f.stranger.Requester, faces[other].Host.ID, name)
		unlisted, _ := node(viewer, f.unlisted)
		require.Equal(t, f.unlisted, unlisted.ID, name)
		require.Equal(t, 1, unlisted.TemplateCount, name)
		data, _ := read(viewer, packFaceNode, map[string]any{"id": uuid.New()})
		require.JSONEq(t, `null`, string(data["node"]), name)
		data, _ = read(viewer, `query($url: String!) { resolve(url: $url) { state node { id } ancestors { id } } }`,
			map[string]any{"url": "/innovation-packs/" + handle + "/" + templateHandle})
		var resolved struct {
			State     string
			Node      struct{ ID uuid.UUID }
			Ancestors []struct{ ID uuid.UUID }
		}
		require.NoError(t, json.Unmarshal(data["resolve"], &resolved))
		require.Equal(t, "OK", resolved.State, name)
		require.Equal(t, f.packTemplate, resolved.Node.ID, name)
		require.True(t, slices.ContainsFunc(resolved.Ancestors, func(a struct{ ID uuid.UUID }) bool { return a.ID == f.listed }), name)
	}

	// the count is the set templates(scope) lists to the same viewer
	data, _ := read(f.stranger, `query($scope: UUID!) { templates(scope: $scope) { id } }`, map[string]any{"scope": f.listed})
	var templates []struct{ ID uuid.UUID }
	require.NoError(t, json.Unmarshal(data["templates"], &templates))
	require.Len(t, templates, 3)

	// neither host nor templateCount selected: no host-face read
	_, statements := read(f.stranger, `query { library(filter: { itemType: INNOVATION_PACK }, first: 20) {
	 edges { node { id ... on InnovationPack { url tags about { displayName } } } } } }`, nil)
	require.Equal(t, 3, statements)
}
