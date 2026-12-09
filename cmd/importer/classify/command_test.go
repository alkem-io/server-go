package classify_test

import (
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/classify"
	"github.com/alkem-io/server-go/internal/testkit"
)

// Execute every declared orphan rule against the restored f155 schema and preserve its typed source keys.
func TestClassifyRunsEveryDeclaredRuleOnTheF155Schema(t *testing.T) {
	pool := testkit.EmptyDatabase(t)
	ctx := t.Context()
	ddl, err := os.ReadFile("testdata/f155-schema.sql")
	require.NoError(t, err)
	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, string(ddl))
	require.NoError(t, err)
	require.NoError(t, conn.Hijack().Close(ctx), "the dump empties search_path on its connection; never return it to the pool")
	conversation, actor, file := uuid.New(), uuid.New(), uuid.New()
	server, standalone, dependent, contributor := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, insert := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO conversation (id, version) VALUES ($1, 1)`, []any{conversation}},
		{`INSERT INTO actor (id, version, type, "nameID") VALUES ($1, 1, 'user', 'nobody')`, []any{actor}},
		{`INSERT INTO conversation_membership ("conversationId", "actorId") VALUES ($1, $2)`, []any{conversation, actor}},
		{`INSERT INTO file_backup_outbox (id, "fileId", "externalID") OVERRIDING SYSTEM VALUE VALUES (7, $1, 'blob')`, []any{file}},
		{`INSERT INTO ai_server (id,version) VALUES ($1,1)`, []any{server}},
		{`INSERT INTO ai_persona (id,version,engine,prompt,"aiServerId") VALUES ($1,1,'generic-openai','{}',$3),($2,1,'generic-openai','{}',$3)`,
			[]any{standalone, dependent, server}},
		{`INSERT INTO actor (id,version,type,"nameID") VALUES ($1,1,'virtual-contributor','unhosted-contributor')`, []any{contributor}},
		{`INSERT INTO virtual_contributor (id,"rowId",settings,"platformSettings","aiPersonaID","listedInStore",
 "searchVisibility","dataAccessMode","interactionModes","bodyOfKnowledgeType")
 VALUES ($1,1,'{}','{}',$2,false,'account','private','','none')`, []any{contributor, dependent}},
	} {
		_, err := pool.Exec(ctx, insert.sql, insert.args...)
		require.NoError(t, err)
	}
	orphaned := map[string]int64{
		"actor": 2, "ai_persona": 1, "conversation": 1, "conversation_membership": 1,
		"file_backup_outbox": 1, "virtual_contributor": 1,
	}
	admitted := map[string]int64{"ai_server": 1, "ai_persona": 1}

	set, err := classify.Declared()
	require.NoError(t, err)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	result, err := classify.Run(ctx, tx, set, false)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	for _, table := range set.Tables {
		require.Equal(t, orphaned[table]+admitted[table], result.Tables[table].Total, table)
		require.EqualValues(t, orphaned[table], result.Tables[table].Orphaned.Len(), table)
	}
	var views int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.views WHERE table_schema = $1`,
		classify.AdmittedSchema).Scan(&views))
	require.Equal(t, 105, views, "one admitted view per f155 legacy table")

	require.Len(t, result.Tables, 105)
	require.Equal(t, []int64{7}, result.Tables["file_backup_outbox"].Orphaned.Ints)
	require.Equal(t, []map[string]uuid.UUID{{"conversationId": conversation, "actorId": actor}}, result.Tables["conversation_membership"].Orphaned.Keys)
	require.ElementsMatch(t, []uuid.UUID{actor, contributor}, result.Tables["actor"].Orphaned.UUIDs)
	require.Equal(t, []int64{7}, result.Tables["file_backup_outbox"].Exclusions["file-backup-outbox-file-gone"].Ints)
	require.Equal(t, []uuid.UUID{dependent}, result.Tables["ai_persona"].Exclusions["ai-persona-refused-virtual-contributors"].UUIDs)
	var kept uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM admitted.ai_persona`).Scan(&kept))
	require.Equal(t, standalone, kept)
}
