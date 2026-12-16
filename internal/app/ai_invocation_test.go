package app

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

type linkedInvocationRepository struct {
	VCInvocationRepository
	input       VCInvocationInput
	completions int
	closeErr    error
}

func (r *linkedInvocationRepository) ReadVCInvocationInput(context.Context, VCInvocationRef) (VCInvocationInput, error) {
	return r.input, nil
}
func (r *linkedInvocationRepository) AcceptVCCompletion(context.Context, VCCompletion) error {
	r.completions++
	return r.closeErr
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
			reader := &ingestionSpaceReader{root: source, child: uuid.New()}
			ingestion := &VCIngestions{Reader: &SubtreeService{Repository: reader}, Repository: reader}
			s := VCInvocations{Repository: repo, Posts: &PostService{Repository: posts}, Ingestions: ingestion}
			ref := VCInvocationRef{InvocationID: uuid.New(), MessageID: uuid.New()}
			input, err := s.Input(t.Context(), ref)
			if readable {
				require.NoError(t, err)
				require.Regexp(t, "^[0-9a-f]{64}$", input.KnowledgeRevision)
				require.Equal(t, []uuid.UUID{source, uuid.Nil}, reader.visited, "questions use the complete ingestion capture")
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

func TestVCInvocationOmitsRevisionWithoutLinkedSpace(t *testing.T) {
	for _, engine := range []string{"expert", "guidance", "generic"} {
		t.Run(engine, func(t *testing.T) {
			input := VCInvocationInput{Engine: engine}
			if engine == "expert" {
				input.KnowledgeID = new(uuid.New())
			}
			s := VCInvocations{Repository: &linkedInvocationRepository{input: input}}
			got, err := s.Input(t.Context(), VCInvocationRef{})
			require.NoError(t, err)
			raw, err := json.Marshal(got)
			require.NoError(t, err)
			require.NotContains(t, string(raw), "knowledgeRevision")
		})
	}
}

type failedCaptureRepository struct {
	VCIngestionRepository
	err error
}

func (r failedCaptureRepository) ReadCapturePosts(context.Context, []uuid.UUID, int, *int) ([]PostPage, error) {
	return nil, r.err
}

func TestVCInvocationSnapshotFailures(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		captureErr, closeErr, wantErr error
		completions                   int
	}{
		{name: "temporary storage failure", captureErr: domain.ErrUnavailable, wantErr: domain.ErrUnavailable},
		{name: "permanent capture limit", captureErr: ErrVCIngestionLimit, wantErr: domain.ErrNotFound, completions: 1},
		{name: "failure close unavailable", captureErr: ErrVCIngestionLimit, closeErr: domain.ErrUnavailable, wantErr: domain.ErrUnavailable, completions: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := uuid.New()
			repo := &linkedInvocationRepository{input: VCInvocationInput{LinkedSpace: true, KnowledgeID: &source}, closeErr: tc.closeErr}
			reader := &ingestionSpaceReader{root: source, child: uuid.New()}
			s := VCInvocations{Repository: repo, Posts: &PostService{Repository: &admissionPostReader{readable: true}},
				Ingestions: &VCIngestions{Reader: &SubtreeService{Repository: reader}, Repository: failedCaptureRepository{VCIngestionRepository: reader, err: tc.captureErr}}}
			ref := VCInvocationRef{InvocationID: uuid.New(), MessageID: uuid.New()}
			for attempt := 1; attempt <= 2; attempt++ {
				input, err := s.Input(t.Context(), ref)
				require.ErrorIs(t, err, tc.wantErr)
				require.Equal(t, VCInvocationInput{}, input, "a failed capture cannot fall back to an unversioned index")
				require.Equal(t, attempt*tc.completions, repo.completions)
			}
		})
	}
}

func TestVCInvocationBatchesWideLinkedSnapshotOnEveryAttempt(t *testing.T) {
	reader := &ingestionSpaceReader{root: uuid.New(), children: make([]uuid.UUID, 999)}
	for i := range reader.children {
		reader.children[i] = uuid.New()
	}
	repo := &linkedInvocationRepository{input: VCInvocationInput{LinkedSpace: true, KnowledgeID: &reader.root}}
	service := VCInvocations{Repository: repo, Posts: &PostService{Repository: &admissionPostReader{readable: true}},
		Ingestions: &VCIngestions{Reader: &SubtreeService{Repository: reader}, Repository: reader}}
	var revision string
	ref := VCInvocationRef{InvocationID: uuid.New(), MessageID: uuid.New()}
	for range 2 {
		reader.visited = nil
		reader.keyCalls = 0
		input, err := service.Input(t.Context(), ref)
		require.NoError(t, err)
		require.NotEmpty(t, input.KnowledgeRevision)
		require.Len(t, reader.visited, 2, "a question or retry must batch the 999-child frontier")
		require.Equal(t, 2, reader.keyCalls)
		if revision != "" {
			require.Equal(t, revision, input.KnowledgeRevision)
		}
		revision = input.KnowledgeRevision
	}
}
