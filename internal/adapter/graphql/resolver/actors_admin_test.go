package resolver

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestActorAdminNodeMapsVerificationState(t *testing.T) {
	row := func(verification *string) app.ActorAdminRow {
		return app.ActorAdminRow{ID: uuid.New(), EntityType: "organization", Handle: "acme", VerificationState: verification}
	}
	for stored, expected := range map[string]model.VerificationState{
		"not_verified": model.VerificationStateNotVerified, "verification_pending": model.VerificationStatePending,
		"manually_verified": model.VerificationStateVerified, "rejected": model.VerificationStateRejected,
		"archived": model.VerificationStateArchived,
	} {
		node, err := actorAdminNode(row(&stored), nil)
		require.NoError(t, err)
		require.Equal(t, &expected, node.(*model.Organization).Verification)
		org := &model.Organization{}
		header := &app.NodeHeader{Details: app.NodeDetails{ReadFieldVerdicts: map[string]bool{"verification": true}}}
		copyOrganizationIdentity(header, &app.ActorIdentity{Verification: &stored}, org)
		require.Equal(t, &expected, org.Verification)
	}
	resolver := &organizationResolver{}
	node, err := actorAdminNode(row(nil), nil)
	require.NoError(t, err)
	value, err := resolver.Verification(t.Context(), node.(*model.Organization))
	require.NoError(t, err)
	require.Nil(t, value)
	unknown := "unknown_state"
	node, err = actorAdminNode(row(&unknown), nil)
	require.NoError(t, err)
	_, err = resolver.Verification(t.Context(), node.(*model.Organization))
	require.ErrorIs(t, err, domain.ErrUnavailable)
}
