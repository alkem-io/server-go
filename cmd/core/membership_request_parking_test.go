package main

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRequestsPageAfterParkingApplicant(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"SCRUB", "KEPT"} {
		t.Run(mode, func(t *testing.T) {
			f := newFileFixture(t)
			configureFileApplication(t, f, "Why?")
			_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES ($1,platform_id(),'users-admin')`, f.admin)
			require.NoError(t, err)
			id, _ := submitFileApplication(t, f, "Synthetic answer")

			const query = `query($space:UUID!,$state:RequestState){requests(resource:$space,state:$state){totalCount edges{node{id state}}}}`
			args := map[string]any{"space": f.space}
			before := f.do(t, f.admin, query, args)
			require.Empty(t, before.Errors)
			require.JSONEq(t, fmt.Sprintf(`{"requests":{"totalCount":1,"edges":[{"node":{"id":%q,"state":"NEW"}}]}}`, id), string(before.Data))

			parked := f.do(t, f.admin, parkActorWitness, map[string]any{"id": f.outsider, "mode": mode})
			require.Empty(t, parked.Errors)
			after := f.do(t, f.admin, query, args)
			require.Empty(t, after.Errors)
			require.JSONEq(t, `{"requests":{"totalCount":0,"edges":[]}}`, string(after.Data))

			args["state"] = "ARCHIVED"
			history := f.do(t, f.admin, query, args)
			require.Empty(t, history.Errors)
			require.JSONEq(t, fmt.Sprintf(`{"requests":{"totalCount":1,"edges":[{"node":{"id":%q,"state":"ARCHIVED"}}]}}`, id), string(history.Data))
			var scrubbed bool
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT answers IS NULL FROM membership_request WHERE id=$1`, id).Scan(&scrubbed))
			require.Equal(t, mode == "SCRUB", scrubbed)
		})
	}
}
