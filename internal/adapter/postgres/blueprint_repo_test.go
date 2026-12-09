package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestRegistryLoaderOutboxBindings(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	data, err := LoadRegistry(ctx, pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(ctx, t, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
	require.NoError(t, err, "production outbox declarations must load")
	var activityBindings int
	for _, binding := range data.Bindings {
		if binding.Capability == "activity" {
			activityBindings++
		}
		assert.NotContains(t, []string{"activity.whiteboard.content.modified.v1", "collab.seed.v1", "collab.reset.v1", "file.copy.v1"}, binding.Kind)
	}
	require.Equal(t, 11, activityBindings)
}

// TestParseOutboxBindings is a unit test for the outbox binding parser with a
// synthetic test-only binding that has a non-empty bindings map. This validates
// owner-based validation and conversion from a capability to a kind.Binding.
func TestParseOutboxBindings(t *testing.T) {
	rows := []sqlc.LoadRegistryOutboxKindsRow{
		{
			Kind: "collab.seed.v1",
			Options: []byte(`{
				"destination": "collab_documents",
				"owner": "collab",
				"bindings": {
					"collab-svc": {
						"owner": "collab",
						"handler": "collab_init",
						"class":   "command",
						"replay":  true,
						"retention": "7d"
					}
				}
			}`),
		},
		{
			Kind: "file.copy.v1",
			Options: []byte(`{
				"destination": "file_documents",
				"owner": "file",
				"bindings": {
					"file-svc": {
						"owner": "file",
						"handler": "file_copy",
						"class":   "command",
						"replay":  false,
						"retention": "1d"
					}
				}
			}`),
		},
	}

	registry, err := parseOutboxRegistry(rows, nil)
	require.NoError(t, err)
	require.Len(t, registry.Bindings, 2)

	byKind := make(map[string]kind.Binding)
	for _, b := range registry.Bindings {
		byKind[b.Kind] = b
	}

	collab := byKind["collab.seed.v1"]
	assert.Equal(t, "collab-svc", collab.Capability)
	assert.True(t, collab.Replayable)

	file := byKind["file.copy.v1"]
	assert.Equal(t, "file-svc", file.Capability)
	assert.False(t, file.Replayable)
}

func TestParseOutboxBindingsReportsDecodeFailure(t *testing.T) {
	cases := []struct {
		name    string
		options []byte
	}{
		{"invalid json", []byte(`not-json`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := []sqlc.LoadRegistryOutboxKindsRow{{Kind: "collab.seed.v1", Options: tc.options}}
			_, err := parseOutboxRegistry(rows, nil)
			assert.Error(t, err, "bad options must return error")
		})
	}
}

// docHandlerSideEffects calls kind.Post("document").SideEffects for each receipt
// document and aggregates the results. No DB required.
func docHandlerSideEffects(t *testing.T, docs []domain.ReceiptDocument) ([]kind.OutboxEvent, error) {
	t.Helper()
	h := kind.Post("document")
	var events []kind.OutboxEvent
	for _, doc := range docs {
		d := doc
		c := kind.Created{Node: kind.Node{ID: d.ID, EntityType: "document"}, Receipt: &d}
		evts, err := h.SideEffects(context.Background(), c)
		if err != nil {
			return nil, err
		}
		events = append(events, evts...)
	}
	return events, nil
}

// TestDocumentSideEffectsUnit verifies the document handler's SideEffects on a
// synthetic receipt: yjs doc → collab.seed.v1, wopi artifact → file.copy.v1.
// No database required.
func TestDocumentSideEffectsUnit(t *testing.T) {
	docYjs := domain.ReceiptDocument{
		ID:       uuid.New(),
		Engine:   "yjs",
		DocType:  "excalidraw",
		Artifact: nil,
		Assets:   map[string]uuid.UUID{},
	}
	artDigest := "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	artFileID := uuid.New()
	docCopy := domain.ReceiptDocument{
		ID:      uuid.New(),
		Engine:  "wopi",
		DocType: "office_sheet",
		Artifact: &domain.ReceiptArtifact{
			Asset:         artDigest,
			Format:        "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
			FormatVersion: 1,
			Assets:        []string{artDigest},
		},
		Assets: map[string]uuid.UUID{artDigest: artFileID},
	}

	events, err := docHandlerSideEffects(t, []domain.ReceiptDocument{docYjs, docCopy})
	require.NoError(t, err)
	require.Len(t, events, 2)

	byID := make(map[uuid.UUID]kind.OutboxEvent)
	for _, e := range events {
		byID[e.AggregateID] = e
	}

	// yjs → collab.seed.v1
	e := byID[docYjs.ID]
	assert.Equal(t, "collab.seed.v1", e.Kind)
	var p map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(e.Payload, &p))
	assert.Contains(t, p, "fingerprint")
	assert.Contains(t, p, "document_id")
	fpJSON := p["fingerprint"]
	var fp string
	require.NoError(t, json.Unmarshal(fpJSON, &fp))
	assert.Len(t, fp, 64, "fingerprint must be 64 hex chars (SHA3-256)")

	// wopi copy → file.copy.v1, artifact populated
	e = byID[docCopy.ID]
	assert.Equal(t, "file.copy.v1", e.Kind)
	require.NoError(t, json.Unmarshal(e.Payload, &p))
	var art struct {
		FileID        uuid.UUID `json:"file_id"`
		Digest        string    `json:"digest"`
		Format        string    `json:"format"`
		FormatVersion int       `json:"format_version"`
	}
	require.NoError(t, json.Unmarshal(p["artifact"], &art))
	assert.Equal(t, artFileID, art.FileID)
	assert.Equal(t, artDigest, art.Digest)
	assert.Equal(t, 1, art.FormatVersion)

	// Determinism: same input → same fingerprint
	events2, err := docHandlerSideEffects(t, []domain.ReceiptDocument{docYjs, docCopy})
	require.NoError(t, err)
	for i, ev := range events {
		assert.Equal(t, ev.Kind, events2[i].Kind)
		assert.JSONEq(t, string(ev.Payload), string(events2[i].Payload))
	}
}
