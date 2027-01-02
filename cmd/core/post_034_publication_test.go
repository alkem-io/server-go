package main

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPost034BoardPublicationFactsOverHTTP(t *testing.T) {
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	for _, publish := range []bool{true, false} {
		var data struct {
			CreatePost struct{ Node struct{ ID uuid.UUID } }
		}
		input := map[string]any{"parent": f.space, "blueprint": post034PollBoard(fmt.Sprintf("Poll board %t", publish)), "publish": publish}
		require.Empty(t, f.call(t, f.admin, postControlsCreateMutation, map[string]any{"in": input}, &data))
		id := data.CreatePost.Node.ID
		if !publish {
			var draft int
			require.NoError(t, f.pool.QueryRow(t.Context(),
				`SELECT count(*) FROM outbox WHERE kind='post.published.v1' AND aggregate_id=$1`, id).Scan(&draft))
			require.Zero(t, draft)
			require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){setPostStatus(id:$id,event:"publish",notify:false){id}}`,
				map[string]any{"id": id}, &data))
		}
		var total, composite int
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*),
 count(*) FILTER(WHERE payload->>'kind'='task_board' AND payload->>'framing_kind'='poll')
 FROM outbox WHERE kind='post.published.v1' AND aggregate_id=$1`, id).Scan(&total, &composite))
		require.Equal(t, 1, total)
		require.Equal(t, total, composite)
	}
}
