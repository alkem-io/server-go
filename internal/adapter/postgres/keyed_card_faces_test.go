package postgres

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// ReadCardFaces is ReadKeyedFaces planned for a card page (#451). The card inbox's selection, and each of its fields, routes
// to it and answers as ReadKeyedFaces does, to the owner, a member of the space, a platform admin and an actor who reads
// none of it: the same faces in the same order, the same carriers and the same decoded page. The keys are page rows (a
// space, a keyed subspace and a post of every kind), user, organization and virtual contributor (AI persona) actors, with a
// parent outside the keys, a comments room and the selected sections, choice sets, choices and links. A field, actor field
// or capability outside the envelope keeps the read on ReadKeyedFaces.
func TestKeyedCardFacesAnswerAsTheKeyedRead(t *testing.T) {
	t.Parallel()
	f, ctx := newActorFactsFixture(t)
	owner, stranger := f.actors[0], f.actors[1]
	// The envelope's fields name no stored reference role and its one actor field binds no attribute, so the card read
	// plans neither.
	var roles, bindings int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM attribute_type WHERE namespace='entity_reference.role'
  AND name=ANY($1::text[])),(SELECT count(*) FROM entity_type_config c,unnest((c.read_projection).entity_attribute_bindings) b
  WHERE c.is_actor AND (array_to_string(b.field_path,'.')=ANY($2::text[]) OR EXISTS(SELECT FROM unnest($2::text[]) a
   WHERE a LIKE array_to_string(b.field_path,'.')||'.%')))`, cardFields, cardActorFields).Scan(&roles, &bindings))
	require.Zero(t, roles, "no stored reference role is named after a card field")
	require.Zero(t, bindings, "no actor attribute is bound to a card actor field")
	var space, sub, post, document, subPost uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Card faces',
 '{"parent_rights_policy":"closed","visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, owner).Scan(&space))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,NULL,'Card sub',
 '{"parent_rights_policy":"closed","visibility":"active"}',NULL,$2)`, space, owner).Scan(&sub))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) VALUES(
 create_entity_with_profile('post',$1,NULL,'Card post',p_created_by=>$2),'document') RETURNING id`, space, owner).Scan(&post))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role) SELECT
 create_entity_with_profile('document',$1,NULL,'Card document',p_created_by=>$2,p_doc_type=>'excalidraw'),'excalidraw','content'
 RETURNING id`, post, owner).Scan(&document))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) VALUES(
 create_entity_with_profile('post',$1,NULL,'Card sub post',p_created_by=>$2),'poll') RETURNING id`, sub, owner).Scan(&subPost))
	var response uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) VALUES(
 create_entity_with_profile('post',$1,NULL,'Card response',p_created_by=>$2),'form_response') RETURNING id`, space, owner).Scan(&response))
	// a keyed subspace holding a post of each remaining kind, and organization and virtual contributor (AI persona) actors
	var keyedSub, organization, agent uuid.UUID
	var kindPosts []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,NULL,'Card keyed sub',
 '{"parent_rights_policy":"inherit","visibility":"active"}',NULL,$2)`, space, owner).Scan(&keyedSub))
	kinds := []string{"text", "link", "cta", "gallery", "event", "task", "task_board", "form", "contributors", "spaces"}
	require.NoError(t, f.pool.QueryRow(ctx, `WITH k AS (SELECT k.kind,k.n FROM unnest($3::text[]) WITH ORDINALITY k(kind,n)),
 p AS (INSERT INTO post(id,content_kind,starts_at) SELECT create_entity_with_profile('post',$1,NULL,'Card '||k.kind||' post',p_created_by=>$2),
  k.kind::public.authz_entity_kind,CASE WHEN k.kind='event' THEN now() END FROM k RETURNING id,content_kind)
 SELECT array_agg(p.id ORDER BY k.n) FROM p JOIN k ON k.kind=p.content_kind::text`, keyedSub, owner, kinds).Scan(&kindPosts))
	var postKinds []string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(kind::text ORDER BY kind::text) FROM post_kind`).Scan(&postKinds))
	require.ElementsMatch(t, postKinds, append([]string{"document", "poll", "form_response"}, kinds...), "a post of every kind is a key")
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization(NULL,'Card organization',p_created_by=>$1)->>'organization_id')::uuid`,
		owner).Scan(&organization))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_agent_graph((SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),
 NULL,'Card VC','generic','{}','none',p_created_by=>$1)->>'agent_id')::uuid`, owner).Scan(&agent))
	// a member of the space and a platform admin (content-full-access, the platform's role over all content; the platform
	// has no plain admin role) read it beside its owner and a stranger
	viewers := map[string]uuid.UUID{}
	for _, role := range []string{"member", "content-full-access"} {
		var user, resource uuid.UUID
		name := "card-" + role + "-" + uuid.NewString()
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph($1,$2,'Card',$3,'Card viewer')->>'user_id')::uuid,
 CASE WHEN $3='member' THEN $4::uuid ELSE platform_id() END`, name, name+"@test.invalid", role, space).Scan(&user, &resource))
		_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,$3)`, user, resource, role)
		require.NoError(t, err)
		viewers[role] = user
	}
	_, err := f.pool.Exec(ctx, `INSERT INTO room(id,kind) VALUES(
 create_entity_with_profile('room',$1,NULL,'Card comments',p_created_by=>$2),'comments')`, post, owner)
	require.NoError(t, err)
	store := registeredStore(t, pgscope.New(f.pool))
	// the first subspace is not a key: it answers as a parent of its post
	keys := append([]uuid.UUID{space, owner, post, document, subPost, response, keyedSub, organization, agent}, kindPosts...)
	// the #419 card inbox's own selection, as its collector builds it for the face read
	card := app.SpaceSelection{Fields: []string{"id", "url", "about", "displayName", "can", "content", "docType", "engine", "contentKind"},
		Can: []string{"read", "edit"}, ActorFields: []string{"id"}, Parents: true, ReferencePaths: []string{"about.displayName", "can.read"},
		CommentRoom: &app.SpaceSelection{Fields: []string{"id"}}, PostFields: app.PostReadFields{Content: true,
			Selected: []string{"url", "about", "can", "content"}, DocumentFields: []string{"id", "docType", "engine", "can"}, PollVotes: true,
			ContributorRefsOnly: true, PostCan: []string{"read"}, DocumentCan: []string{"read", "edit"}}}
	with := func(fields, actorFields, can []string) app.SpaceSelection {
		selection := card
		selection.Fields, selection.ActorFields, selection.Can = fields, actorFields, can
		return selection
	}
	params := func(selection app.SpaceSelection) (sqlc.ReadSubtreePageParams, []string) {
		query := app.SubtreeQuery{IDs: keys, Keyed: true, Selection: selection}
		return store.fullPageParams(&query, nil, nil, len(keys))
	}
	// the poll's selected choice set and choice, the post's selected link and a form response's selected section, of the
	// registry's own meta selection
	selected, _ := params(card)
	require.NotEmpty(t, selected.MetaSections)
	require.NotEmpty(t, selected.MetaChoices)
	require.NotEmpty(t, selected.MetaLinks)
	_, err = f.pool.Exec(ctx, `WITH s AS (INSERT INTO choice_set(attribute_type_id,owner_entity_id,name) VALUES($2,$1,'default') RETURNING id)
 INSERT INTO choice(choice_set_id,value) SELECT id,'Card choice' FROM s`, subPost, selected.MetaChoices[0])
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO link(owner_entity_id,role,uri,title,created_by) VALUES($1,$2,'https://card.test/','Card link',$3)`,
		post, selected.MetaLinks[0], owner)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by) VALUES($1,$2,'{}',$3)`,
		response, selected.MetaSections[0], owner)
	require.NoError(t, err)
	var routed []string
	sameRows := func(t *testing.T, viewer uuid.UUID, selection app.SpaceSelection) []sqlc.ReadSubtreePageRow {
		t.Helper()
		p, fields := params(selection)
		require.True(t, cardFaces(p), "the selection is inside the card envelope")
		routed = append(routed, p.Fields...)
		var cards, keyed []sqlc.ReadSubtreePageRow
		bound := app.WithActor(ctx, app.ActorContext{Requester: viewer, Effective: viewer})
		require.NoError(t, store.WithReadTransaction(bound, func(ctx context.Context, b *BoundStore) error {
			c, err := b.q.ReadCardFaces(ctx, cardFacesParams(p))
			if err != nil {
				return err
			}
			k, err := b.q.ReadKeyedFaces(ctx, sqlc.ReadKeyedFacesParams(p))
			for i := range c {
				cards = append(cards, sqlc.ReadSubtreePageRow(c[i]))
			}
			for i := range k {
				keyed = append(keyed, sqlc.ReadSubtreePageRow(k[i]))
			}
			return err
		}))
		// A row carries a face and, beside it, a carrier paired with it for transport only: the faces come in the same order,
		// the carriers as the same set.
		require.Len(t, cards, len(keyed))
		answered := map[uuid.UUID]bool{}
		cardCarriers, keyedCarriers := make([]string, 0, len(keyed)), make([]string, 0, len(keyed))
		for i := range keyed {
			face, carrier := splitCardRow(keyed[i])
			cardFace, cardCarrier := splitCardRow(cards[i])
			require.Equal(t, face, cardFace)
			keyedCarriers, cardCarriers = append(keyedCarriers, carrier), append(cardCarriers, cardCarrier)
			if keyed[i].ID != nil {
				answered[*keyed[i].ID] = true
			}
		}
		require.ElementsMatch(t, keyedCarriers, cardCarriers)
		for _, key := range keys {
			require.True(t, answered[key], "the keyed read answers %s", key)
		}
		want, err := store.decodeSubtreePage(keyed, fields, selection)
		require.NoError(t, err)
		got, err := store.decodeSubtreePage(cards, fields, selection)
		require.NoError(t, err)
		require.Equal(t, want, got)
		return keyed
	}
	for _, viewer := range []struct {
		name string
		id   uuid.UUID
	}{{"owner", owner}, {"member", viewers["member"]}, {"platform admin", viewers["content-full-access"]}, {"stranger", stranger}} {
		t.Run(viewer.name, func(t *testing.T) {
			for _, field := range card.Fields {
				t.Run(field, func(t *testing.T) { sameRows(t, viewer.id, with([]string{"id", field}, card.ActorFields, card.Can)) })
			}
			t.Run("the card selection", func(t *testing.T) {
				// the owner's card page holds every kind of face and carrier the card read plans
				shapes := map[string]bool{}
				for _, row := range sameRows(t, viewer.id, card) {
					if row.Ref != nil {
						shapes["ref "+*row.Ref] = true
					}
					shapes["carrier "+row.MetaCarrier] = row.MetaCarrier != ""
				}
				if viewer.id == owner {
					for _, shape := range []string{"ref page", "ref actor", "ref parent", "ref room_ref", "carrier section", "carrier choice_set",
						"carrier choice", "carrier link_role", "carrier selected_reference"} {
						require.True(t, shapes[shape], "the card page holds a %s", shape)
					}
				}
			})
		})
	}
	slices.Sort(routed)
	require.Equal(t, cardFields, slices.Compact(routed), "the loop covers every field of the envelope, and the envelope no other")
	for _, outside := range []app.SpaceSelection{with([]string{"id", "tags"}, nil, nil), with([]string{"id", "tagline"}, nil, nil),
		with([]string{"id"}, []string{"id", "displayName"}, nil), with([]string{"id"}, nil, []string{"read", "update"})} {
		p, _ := params(outside)
		require.False(t, cardFaces(p), "%v %v %v is outside the card envelope", outside.Fields, outside.ActorFields, outside.Can)
	}
	bound := app.WithActor(ctx, app.ActorContext{Requester: owner, Effective: owner})
	page, err := store.ReadSubtreePage(bound, app.SubtreeQuery{IDs: keys, Keyed: true, Selection: app.SpaceSelection{Fields: []string{"id", "tags"}}},
		nil, nil, len(keys))
	require.NoError(t, err)
	require.NotNil(t, page.Headers[space])
}

// splitCardRow parts a face row into its face and the carrier paired with it.
func splitCardRow(r sqlc.ReadSubtreePageRow) (sqlc.ReadSubtreePageRow, string) {
	carrier := fmt.Sprintf("%v|%v|%v|%v|%v|%s|%v|%v|%v|%v|%v|%v|%v", r.MetaOwner, r.MetaCarrier, cardValue(r.MetaKey), r.MetaItem, r.MetaOrder,
		r.MetaValue, cardValue(r.MetaText), cardValue(r.MetaDetail), cardValue(r.MetaURI), r.MetaFlags, cardValue(r.MetaFileID), cardValue(r.MetaFileMime), cardValue(r.MetaFileSize))
	r.MetaOwner, r.MetaCarrier, r.MetaKey, r.MetaItem, r.MetaOrder, r.MetaValue = sqlc.ReadSubtreePageRow{}.MetaOwner, "", nil, sqlc.ReadSubtreePageRow{}.MetaItem, sqlc.ReadSubtreePageRow{}.MetaOrder, nil
	r.MetaText, r.MetaDetail, r.MetaURI, r.MetaFlags, r.MetaFileID, r.MetaFileMime, r.MetaFileSize = nil, nil, nil, nil, nil, nil, nil
	return r, carrier
}

// cardValue is the value a nullable column points at, nil when it is NULL.
func cardValue[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}
