package app

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

type linkedInvocationRepository struct {
	VCInvocationRepository
	input       VCInvocationInput
	completions int
}

func (r *linkedInvocationRepository) ReadVCInvocationInput(context.Context, VCInvocationRef) (VCInvocationInput, error) {
	return r.input, nil
}
func (r *linkedInvocationRepository) AcceptVCCompletion(context.Context, VCCompletion) error {
	r.completions++
	return nil
}

type admissionPostReader struct {
	fields   PostReadFields
	actor    ActorContext
	readable bool
}

func (r *admissionPostReader) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	return read(ctx)
}
func (r *admissionPostReader) ReadPosts(ctx context.Context, _ uuid.UUID, requests []PostReadRequest) ([]PostPage, error) {
	r.fields = requests[0].Fields
	r.actor = ActorFrom(ctx)
	return []PostPage{{Key: requests[0].Key, Parent: requests[0].Parent, Readable: r.readable}}, nil
}

func TestVCInvocationRechecksPublicParentWithoutPosts(t *testing.T) {
	for _, readable := range []bool{true, false} {
		t.Run(map[bool]string{true: "readable", false: "restricted"}[readable], func(t *testing.T) {
			source := uuid.New()
			repo := &linkedInvocationRepository{input: VCInvocationInput{LinkedSpace: true, KnowledgeID: &source}}
			posts := &admissionPostReader{readable: readable}
			s := VCInvocations{Repository: repo, Posts: &PostService{Repository: posts}}
			ref := VCInvocationRef{InvocationID: uuid.New(), MessageID: uuid.New()}
			_, err := s.Input(t.Context(), ref)
			if readable {
				require.NoError(t, err)
				require.Zero(t, repo.completions)
			} else {
				require.ErrorIs(t, err, domain.ErrNotFound)
				require.Equal(t, 1, repo.completions)
			}
			require.True(t, posts.actor.Anonymous)
			require.True(t, posts.fields.ParentOnly, "question admission needs the parent's READ verdict without a feed")
		})
	}
}
