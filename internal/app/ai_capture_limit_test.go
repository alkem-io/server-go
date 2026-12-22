package app

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

type captureLimitInputRepository struct {
	SubtreeRepository
	job         VCIngestionJob
	header      *NodeHeader
	posts       []PostPage
	postsErr    error
	completions []VCIngestionCompletion
}

func (r *captureLimitInputRepository) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	return read(ctx)
}

func (r *captureLimitInputRepository) ReadSubtreePage(_ context.Context, q SubtreeQuery, _ *uuid.UUID, _ *string, _ int) (*SubtreeListing, error) {
	rows := q.IDs
	if q.Root != uuid.Nil {
		rows = []uuid.UUID{q.Root}
	}
	headers := BootDocument{}
	for _, id := range rows {
		headers[id] = r.header
	}
	return &SubtreeListing{Rows: rows, Headers: headers, RootVisible: true, FiltersValid: true, CursorValid: true, Ended: true}, nil
}

func (r *captureLimitInputRepository) ReadVCIngestion(context.Context, VCIngestionRef) (VCIngestionState, error) {
	return VCIngestionState{Job: r.job}, nil
}

func (r *captureLimitInputRepository) StartVCIngestion(context.Context, VCIngestionRef, VCIngestionJob) error {
	return nil
}

func (r *captureLimitInputRepository) AcceptVCIngestionCompletion(_ context.Context, c VCIngestionCompletion) error {
	r.completions = append(r.completions, c)
	return nil
}

func (r *captureLimitInputRepository) ReadCapturePosts(context.Context, []uuid.UUID, int, *int) ([]PostPage, error) {
	if r.postsErr != nil {
		return nil, r.postsErr
	}
	return r.posts, nil
}

func (r *captureLimitInputRepository) ReadCaptureSpaceKeys(context.Context, []uuid.UUID, int) ([]uuid.UUID, error) {
	return nil, nil
}

func captureLimitHeader(source uuid.UUID, title, content string) *NodeHeader {
	header := &NodeHeader{ID: source, Type: "space", DisplayName: new(title), Privileges: []string{"READ"},
		Details: NodeDetails{ReadFieldPrivileges: map[string]string{"description": "READ"}}}
	if content != "" {
		header.Details.Meta = &Meta{Description: new(content)}
	}
	return header
}

func requireCaptureLimitLog(t *testing.T, output *bytes.Buffer, contributor, source uuid.UUID, limit string, forbidden ...string) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	require.Len(t, lines, 1, output.String())
	var record map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &record))
	require.Equal(t, "vc_capture_limit", record["reason"])
	require.Equal(t, limit, record["limit"])
	require.Equal(t, contributor.String(), record["actorId"])
	require.Equal(t, source.String(), record["entityId"])
	for _, value := range forbidden {
		require.NotContains(t, lines[0], value)
	}
}

func TestVCCaptureLimitLogsForIngestionInput(t *testing.T) {
	for _, tc := range []struct {
		name     string
		limit    string
		posts    []PostPage
		postsErr error
		content  string
	}{
		{name: "candidate budget", limit: vcCaptureLimitCandidates, postsErr: ErrVCIngestionLimit, content: "private-source-marker"},
		{name: "per-parent posts", limit: vcCaptureLimitPosts,
			posts: []PostPage{{Readable: true, Rows: make([]*PostDocument, 101)}}, content: "private-source-marker"},
		{name: "text bytes", limit: vcCaptureLimitText,
			content: "private-source-marker" + strings.Repeat("x", ingestionByteLimit)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			ctx := WithRequestLogger(t.Context(), logging.New(&output, "core", logging.Settings{}))
			contributor, source := uuid.New(), uuid.New()
			repo := &captureLimitInputRepository{
				job:      VCIngestionJob{PersonaID: uuid.New(), Type: "space", SourceID: &source},
				header:   captureLimitHeader(source, "private-title-marker", tc.content),
				posts:    tc.posts,
				postsErr: tc.postsErr,
			}
			service := VCIngestions{Reader: &SubtreeService{Repository: repo}, Repository: repo}
			ref := VCIngestionRef{InvocationID: uuid.New(), AgentID: contributor}
			input, err := service.Input(ctx, ref)
			require.ErrorIs(t, err, domain.ErrNotFound)
			require.Equal(t, VCIngestionInput{}, input)
			require.Len(t, repo.completions, 1)
			require.Equal(t, VCIngestionCompletion{VCIngestionRef: ref, Version: 1, Failed: true}, repo.completions[0])
			requireCaptureLimitLog(t, &output, contributor, source, tc.limit, "private-source-marker", "private-title-marker")
		})
	}
}

func TestVCInvocationCaptureLimitLogsForQuestionRevision(t *testing.T) {
	for _, tc := range []struct {
		name     string
		limit    string
		posts    []PostPage
		postsErr error
		content  string
	}{
		{name: "candidate budget", limit: vcCaptureLimitCandidates, postsErr: ErrVCIngestionLimit, content: "private-source-marker"},
		{name: "per-parent posts", limit: vcCaptureLimitPosts,
			posts: []PostPage{{Readable: true, Rows: make([]*PostDocument, 101)}}, content: "private-source-marker"},
		{name: "text bytes", limit: vcCaptureLimitText,
			content: "private-source-marker" + strings.Repeat("x", ingestionByteLimit)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			ctx := WithRequestLogger(t.Context(), logging.New(&output, "core", logging.Settings{}))
			contributor, source := uuid.New(), uuid.New()
			repo := &linkedInvocationRepository{input: VCInvocationInput{
				LinkedSpace: true, AgentID: contributor, KnowledgeID: &source, Message: "private-question-marker",
			}}
			capture := &captureLimitInputRepository{
				job:      VCIngestionJob{PersonaID: uuid.New(), Type: "space", SourceID: &source},
				header:   captureLimitHeader(source, "private-title-marker", tc.content),
				posts:    tc.posts,
				postsErr: tc.postsErr,
			}
			service := VCInvocations{Repository: repo, Posts: &PostService{Repository: &admissionPostReader{readable: true}},
				Ingestions: &VCIngestions{Reader: &SubtreeService{Repository: capture}, Repository: capture}}
			ref := VCInvocationRef{InvocationID: uuid.New(), MessageID: uuid.New()}
			input, err := service.Input(ctx, ref)
			require.ErrorIs(t, err, domain.ErrNotFound)
			require.Equal(t, VCInvocationInput{}, input)
			require.Equal(t, 1, repo.completions)
			requireCaptureLimitLog(t, &output, contributor, source, tc.limit,
				"private-source-marker", "private-title-marker", "private-question-marker")
		})
	}
}
