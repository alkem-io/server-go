package kind_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

func TestInitializationFingerprintRetainsTheBlueprintWireContract(t *testing.T) {
	const artifactDigest = "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	for _, fixture := range []struct {
		kind, engine, docType, fingerprint string
		artifact                           *domain.ReceiptArtifact
	}{
		{"collab.seed.v1", "yjs", "excalidraw", "97202b3e0cd621cae1aeb4dc92d373583e979cf8c6a19a079962364f41ba669e", nil},
		{"file.copy.v1", "wopi", "office_sheet", "82903df2302e1dd276cbb46346b197dd98c92a13fbd12a4e3e0287e842cd8bc2",
			&domain.ReceiptArtifact{Asset: artifactDigest, Format: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", FormatVersion: 1}},
	} {
		t.Run(fixture.kind, func(t *testing.T) {
			receipt := domain.ReceiptDocument{ID: uuid.New(), Engine: fixture.engine, DocType: fixture.docType,
				Artifact: fixture.artifact, Assets: map[string]uuid.UUID{}}
			if fixture.artifact != nil {
				receipt.Assets[artifactDigest] = uuid.New()
			}
			events, err := kind.Post("document").SideEffects(t.Context(), kind.Created{
				Node: kind.Node{ID: receipt.ID, EntityType: "document"}, Receipt: &receipt,
			})
			require.NoError(t, err)
			require.Len(t, events, 1)
			require.Equal(t, fixture.kind, events[0].Kind)
			require.Equal(t, receipt.ID, events[0].AggregateID, "the command is published under the document it initializes")
			var command domain.DocumentInitialization
			require.NoError(t, json.Unmarshal(events[0].Payload, &command))
			require.Equal(t, fixture.fingerprint, command.Fingerprint)
			if fixture.artifact != nil {
				require.Equal(t, receipt.Assets[artifactDigest], command.Artifact.FileID, "the artifact names the file the receipt stored")
				require.Equal(t, artifactDigest, command.Artifact.Digest)
			}
			recomputed, err := command.SemanticFingerprint(events[0].Kind)
			require.NoError(t, err)
			require.Equal(t, fixture.fingerprint, recomputed, "the receiving core shares the producer's exact semantic fingerprint")
			command.DocumentID = uuid.New()
			if command.Artifact != nil {
				command.Artifact.FileID = uuid.New()
				command.Assets[artifactDigest] = command.Artifact.FileID
			}
			relocated, err := command.SemanticFingerprint(events[0].Kind)
			require.NoError(t, err)
			require.Equal(t, fixture.fingerprint, relocated, "moving physical files does not change the destination intent")
			command.ExpectedVersion++
			next, err := command.SemanticFingerprint(events[0].Kind)
			require.NoError(t, err)
			require.NotEqual(t, fixture.fingerprint, next, "a new expected version is a different operation")
		})
	}
}
