package app_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestActAsScopeUsesTheDeclaredPrefixAndReturnsATypedActor(t *testing.T) {
	actor := uuid.New()
	rule := app.ConsentRule{ActAsPrefix: "urn:test:acting:"}
	scopes := []string{"urn:matrix:client:api:*", "urn:matrix:client:device:DEVICE", rule.ActAsPrefix + actor.String()}
	selected, err := rule.ActAs(scopes)
	require.NoError(t, err)
	require.NotNil(t, selected)
	require.Equal(t, actor, *selected)
	for _, rule := range []app.ConsentRule{{}, {ActAsPrefix: "urn:another:acting:"}} {
		selected, err := rule.ActAs(scopes)
		require.NoError(t, err)
		require.Nil(t, selected, "no implicit acting-identity namespace")
	}
}

func TestActAsScopeRejectsMalformedNilAndMultipleActorSelections(t *testing.T) {
	rule := app.ConsentRule{ActAsPrefix: "urn:alkemio:act-as:"}
	actorScope := rule.ActAsPrefix + uuid.New().String()
	for name, scopes := range map[string][]string{
		"malformed":  {rule.ActAsPrefix + "not-a-uuid"},
		"empty":      {rule.ActAsPrefix},
		"nil actor":  {rule.ActAsPrefix + uuid.Nil.String()},
		"repeated":   {actorScope, actorScope},
		"two actors": {actorScope, rule.ActAsPrefix + uuid.New().String()},
	} {
		t.Run(name, func(t *testing.T) {
			selected, err := rule.ActAs(scopes)
			require.ErrorIs(t, err, domain.ErrInvalid)
			require.Nil(t, selected)
		})
	}
}
