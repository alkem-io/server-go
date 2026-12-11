package http

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestContinuationsRejectIncompleteIdentity(t *testing.T) {
	actor := uuid.New()
	for _, identity := range []app.ActingIdentity{{Requester: actor}, {Effective: actor}} {
		require.ErrorIs(t, app.ValidateContinuationIdentity(identity), domain.ErrInvalid)
	}
}
