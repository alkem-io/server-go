package app

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

type templateKindRepository struct {
	TemplateUseRepository
	state TemplateUseState
}

func (r *templateKindRepository) State(context.Context, uuid.UUID, uuid.UUID) (TemplateUseState, error) {
	return r.state, nil
}

func TestNewAuthzTemplateKindAdmission(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     AuthorizationEntityKind
		readable bool
		ready    bool
		want     error
	}{
		{"matching kind", "space", true, true, nil},
		{"wrong kind", "post", true, true, domain.ErrInvalid},
		{"unreadable masks kind and readiness", "post", false, false, domain.ErrNotFound},
		{"unready", "space", true, false, ErrTemplateNotReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture, level := time.Unix(1234, 0), int32(1)
			repo := &templateKindRepository{state: TemplateUseState{
				Kind: tc.kind, Readable: tc.readable, Ready: tc.ready,
				CapturedAt: &capture, Level: &level,
			}}
			actor, id := uuid.New(), uuid.New()
			result, err := readTemplateUseState(context.Background(), repo, actor, id, "space")
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.kind, result.Kind)
			require.Same(t, &capture, result.CapturedAt)
			require.Same(t, &level, result.Level)
		})
	}
}
