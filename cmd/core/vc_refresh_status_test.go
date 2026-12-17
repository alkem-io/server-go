package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestAgentKnowledgeRefreshStatus(t *testing.T) {
	for _, engine := range []string{"guidance", "expert"} {
		t.Run(engine, func(t *testing.T) {
			f := newDocumentFixture(t)
			source := "owned"
			if engine == "guidance" {
				source = "none"
			}
			agent := ingestionAgent(t, f, engine, source, nil)
			require.Equal(t, refreshStatus{}, readRefreshStatus(t, f, agent))

			ref := ingestionRefresh(t, f, agent)[0]
			require.Equal(t, refreshStatus{InProgress: true}, readRefreshStatus(t, f, agent))
			var status string
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, ref.InvocationID).Scan(&status))
			require.Equal(t, "pending", status, "reading status must not start work")
			ingestionHTTPInput(t, f.services.vcIngestions, ref)
			require.Equal(t, refreshStatus{InProgress: true}, readRefreshStatus(t, f, agent))
			require.NoError(t, f.services.vcIngestions.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1}))
			stamp := ingestionStamp(t, f, agent)
			require.NotNil(t, stamp)

			requireRefreshStamp(t, stamp, false, readRefreshStatus(t, f, agent))

			retry := ingestionRefresh(t, f, agent)[0]
			requireRefreshStamp(t, stamp, true, readRefreshStatus(t, f, agent))
			ingestionHTTPInput(t, f.services.vcIngestions, retry)
			requireRefreshStamp(t, stamp, true, readRefreshStatus(t, f, agent))
			require.NoError(t, f.services.vcIngestions.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: retry, Version: 1, Failed: true}))
			requireRefreshStamp(t, stamp, false, readRefreshStatus(t, f, agent))

			// A previous success remains visible after selecting a different source.
			require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!,$source:UUID!){updateAgent(id:$id,knowledge:$source){id}}`, map[string]any{"id": agent, "source": f.space}, new(any)))
			requireRefreshStamp(t, stamp, false, readRefreshStatus(t, f, agent))
		})
	}
}
