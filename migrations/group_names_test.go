package migrations_test

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

// The web client stored the picked people's names as a new group's name (#252). Upgrading clears a name only when
// each part names a different member other than the creator, so the group shows its members per viewer again.
func TestUpgradeClearsGeneratedGroupNames(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	released := fstest.MapFS{}
	names, err := fs.Glob(migrations.FS, "*.up.sql")
	require.NoError(t, err)
	for _, name := range names {
		if strings.HasSuffix(name, "_clear_generated_group_names.up.sql") {
			break
		}
		body, err := migrations.FS.ReadFile(name)
		require.NoError(t, err)
		released[name] = &fstest.MapFile{Data: body}
	}
	pool := testkit.EmptyDatabase(t)
	require.NoError(t, migrations.UpFrom(ctx, pool, released))
	people := map[string]uuid.UUID{}
	for _, name := range []string{"Creator", "Ann", "Bob", "Cid", "Dee"} {
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph($1,$1||'@test.invalid',$2,'Person',$2||' Person')->>'user_id')::uuid`,
			strings.ToLower(name), name).Scan(&id))
		people[name] = id
	}
	created := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	group := func(name string, members ...string) uuid.UUID {
		var room uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT create_entity_with_profile('room',(SELECT id FROM entity WHERE entity_type='messaging'),
 NULL,$1,'Our topic',p_created_by=>$2,p_detail=>'{"kind":"group"}',p_created_at=>$3)`, name, people["Creator"], created).Scan(&room))
		_, err := pool.Exec(ctx, `UPDATE entity SET updated_at=$2 WHERE id=$1`, room, created)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,issued_by) VALUES($2,$1,'admin',$2)`, room, people["Creator"])
		require.NoError(t, err)
		for _, member := range members {
			_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,issued_by) VALUES($2,$1,'member',$3)`, room, people[member], people["Creator"])
			require.NoError(t, err)
		}
		return room
	}
	generated := group("Bob Person, Ann Person", "Ann", "Bob", "Cid")
	departed := group("Ann Person, Dee Person", "Ann")
	_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,kind_id,sender_id,state_key,payload,origin_server_ts)
 SELECT $1,id,$2::uuid,$2::uuid::text,jsonb_build_object('membership','leave','refs',jsonb_build_object('actors',jsonb_build_array($2::uuid),'subjects','[]'::jsonb)),1
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='member'`, departed, people["Dee"])
	require.NoError(t, err)
	kept := map[string]uuid.UUID{
		"listed person left unrecorded": group("Ann Person, Dee Person", "Ann"),
		"names the creator":             group("Creator Person, Ann Person", "Ann"),
		"deliberate name":               group("Plans, ideas", "Ann", "Bob"),
		"one name":                      group("Ann Person", "Ann", "Bob"),
		"a name twice":                  group("Ann Person, Ann Person", "Ann", "Bob"),
	}

	require.NoError(t, migrations.Up(ctx, pool))
	require.NoError(t, migrations.Check(ctx, pool))
	for _, room := range []uuid.UUID{generated, departed} {
		var name *string
		var topic string
		var changed time.Time
		require.NoError(t, pool.QueryRow(ctx, `SELECT p.display_name,p.tagline,e.updated_at FROM profile p JOIN entity e ON e.id=p.entity_id WHERE p.entity_id=$1`,
			room).Scan(&name, &topic, &changed))
		require.Nil(t, name, "a generated name is cleared")
		require.Equal(t, "Our topic", topic, "the group keeps its topic")
		require.True(t, changed.After(created), "the clear is the room's change")
	}
	for why, room := range kept {
		var name *string
		require.NoError(t, pool.QueryRow(ctx, `SELECT display_name FROM profile WHERE entity_id=$1`, room).Scan(&name))
		require.NotNil(t, name, why)
	}
}
