package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// setLabels is gated by UPDATE on the labelled entity, behind READ. A user labels themself; another user's entity is
// refused, a space the caller reads without UPDATE is FORBIDDEN, and a space the caller cannot read is absent.
func TestSetLabelsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFileFixture(t)
	const set = `mutation($entity:UUID!,$values:[String!]!){setLabels(input:{entity:$entity,name:"skills",values:$values}){id}}`
	labels := func(entity uuid.UUID) (count int) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM label WHERE entity_id=$1`, entity).Scan(&count))
		return count
	}
	send := func(actor, entity uuid.UUID) []string {
		t.Helper()
		return f.do(t, actor, set, map[string]any{"entity": entity, "values": []string{"seeker"}}).codes()
	}
	require.Empty(t, send(f.member, f.member))
	require.Equal(t, 1, labels(f.member))

	require.Equal(t, []string{"FORBIDDEN"}, send(f.outsider, f.member), "another user's entity")
	require.Equal(t, []string{"FORBIDDEN"}, send(f.member, f.space), "a member reads the space and may not update it")
	require.Equal(t, []string{"NOT_FOUND"}, send(f.outsider, f.space), "a space the caller cannot read")
	require.Equal(t, 1, labels(f.member), "a refused write changes nothing")
	require.Zero(t, labels(f.space))

	require.Equal(t, []string{"VALIDATION"}, f.do(t, f.member, `mutation($entity:UUID!){setLabels(input:{entity:$entity,values:["seeker"]}){id}}`,
		map[string]any{"entity": f.member}).codes(), "neither a choice set nor a name")
}
