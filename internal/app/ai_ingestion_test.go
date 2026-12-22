package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

func TestVCIngestionSelection(t *testing.T) {
	agent, persona, source := uuid.New(), uuid.New(), uuid.New()
	p := AgentPersona{ID: persona, Kind: "vc", Engine: "expert", Knowledge: &source}
	job, err := ingestionJob(p, "knowledge_base")
	require.NoError(t, err)
	require.Equal(t, source, *job.SourceID)
	require.Equal(t, persona, job.PersonaID)
	require.True(t, ValidVCIngestionJob(job, p, "knowledge_base"))
	require.False(t, ValidVCIngestionJob(job, p, "post"))
	p.Engine = "guidance"
	job, err = ingestionJob(p, "knowledge_base")
	require.NoError(t, err)
	require.Equal(t, "website", job.Type)
	require.Nil(t, job.SourceID)
	require.True(t, job.matches(p))
	changedSource := p
	changedSource.Knowledge = new(uuid.New())
	require.True(t, ValidVCIngestionJob(job, changedSource, "space"))
	changedSource.Knowledge = nil
	require.True(t, ValidVCIngestionJob(job, changedSource, ""))
	require.True(t, ValidVCIngestionJob(job, p, ""))
	invalid := job
	invalid.SourceID = &source
	require.False(t, ValidVCIngestionJob(invalid, p, ""))
	changed := p
	changed.ID = agent
	require.False(t, job.matches(changed))
	p.Engine = "openai-assistant"
	_, err = ingestionJob(p, "")
	require.ErrorIs(t, err, domain.ErrInvalid)
}

func TestVCGuidanceInputIsOneOrderedSnapshot(t *testing.T) {
	s := VCIngestions{Reader: &SubtreeService{Repository: ingestionReadScope{}}, Repository: revisionIngestionRepository{
		job: VCIngestionJob{PersonaID: uuid.New(), Type: "website"},
	}}
	input, err := s.Input(t.Context(), VCIngestionRef{InvocationID: uuid.New(), AgentID: uuid.New()})
	require.NoError(t, err)
	raw, err := json.Marshal(input)
	require.NoError(t, err)
	require.JSONEq(t, `{"personaId":"`+input.PersonaID.String()+`","purpose":"knowledge","type":"website","baseUrls":["https://alkem.io","https://welcome.alkem.io","https://www.alkemio.org"]}`, string(raw))
	require.Equal(t, []string{"https://alkem.io", "https://welcome.alkem.io", "https://www.alkemio.org"}, input.BaseURLs)
}

func TestVCIngestionEligibilityReasons(t *testing.T) {
	for _, tc := range []struct {
		engine, source, message, code string
		knowledge                     bool
	}{
		{engine: "openai-assistant", code: "KNOWLEDGE_REFRESH_UNSUPPORTED_ENGINE", message: "This contributor engine does not support knowledge refresh."},
		{engine: "generic", code: "KNOWLEDGE_REFRESH_SOURCE_REQUIRED", message: "Select a space or owned knowledge source before refreshing knowledge."},
		{engine: "expert", source: "post", knowledge: true, code: "KNOWLEDGE_REFRESH_SOURCE_REQUIRED", message: "Select a space or owned knowledge source before refreshing knowledge."},
	} {
		t.Run(tc.engine+tc.source, func(t *testing.T) {
			p := AgentPersona{ID: uuid.New(), Kind: "vc", Engine: tc.engine}
			if tc.knowledge {
				p.Knowledge = new(uuid.New())
			}
			_, err := ingestionType(p, tc.source)
			var validation *ValidationError
			require.ErrorAs(t, err, &validation)
			require.Equal(t, tc.message, validation.Message)
			require.Equal(t, tc.code, validation.Code)
			require.ErrorIs(t, err, domain.ErrInvalid)
		})
	}
}

type staleIngestionRepository struct {
	VCIngestionRepository
	stage              string
	reads, completions int
	completion         VCIngestionCompletion
}

func (r *staleIngestionRepository) ReadVCIngestion(context.Context, VCIngestionRef) (VCIngestionState, error) {
	r.reads++
	if r.stage == "initial" || r.stage == "scope" && r.reads == 2 {
		return VCIngestionState{}, domain.ErrNotFound
	}
	return VCIngestionState{Job: VCIngestionJob{Type: "website"}}, nil
}
func (r *staleIngestionRepository) StartVCIngestion(context.Context, VCIngestionRef, VCIngestionJob) error {
	return domain.ErrNotFound
}
func (r *staleIngestionRepository) AcceptVCIngestionCompletion(_ context.Context, c VCIngestionCompletion) error {
	r.completions++
	r.completion = c
	return nil
}

type ingestionReadScope struct{ SubtreeRepository }

func (ingestionReadScope) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	return read(ctx)
}

func TestVCIngestionInputClosesEveryStaleStage(t *testing.T) {
	for _, stage := range []string{"initial", "scope", "start"} {
		t.Run(stage, func(t *testing.T) {
			repository := &staleIngestionRepository{stage: stage}
			service := VCIngestions{Repository: repository, Reader: &SubtreeService{Repository: ingestionReadScope{}}}
			ref := VCIngestionRef{InvocationID: uuid.New(), AgentID: uuid.New()}
			_, err := service.Input(t.Context(), ref)
			require.ErrorIs(t, err, domain.ErrNotFound)
			require.Equal(t, 1, repository.completions, "stale inputs close their correlated job without a worker completion")
			require.Equal(t, VCIngestionCompletion{VCIngestionRef: ref, Version: 1, Failed: true}, repository.completion)
		})
	}
}

type ingestionSpaceReader struct {
	SubtreeRepository
	revisionIngestionRepository
	root, child uuid.UUID
	children    []uuid.UUID
	visited     []uuid.UUID
	keyCalls    int
}

func (r *ingestionSpaceReader) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	return read(ctx)
}

func (r *ingestionSpaceReader) ReadSubtreePage(_ context.Context, q SubtreeQuery, after *uuid.UUID, _ *string, first int) (*SubtreeListing, error) {
	r.visited = append(r.visited, q.Root)
	rows := q.IDs
	if q.Root != uuid.Nil {
		rows = []uuid.UUID{q.Root}
	}
	if after != nil {
		at := slices.Index(rows, *after)
		if at < 0 {
			return nil, domain.ErrInvalid
		}
		rows = rows[at+1:]
	}
	rows = rows[:min(len(rows), first+1)]
	headers := BootDocument{}
	for _, id := range rows {
		privileges := []string{"READ_META"}
		if id != r.child {
			privileges = append(privileges, "READ")
		}
		headers[id] = &NodeHeader{ID: id, Type: "space", DisplayName: new("Small title"), Privileges: privileges,
			Details: NodeDetails{ReadFieldPrivileges: map[string]string{"description": "READ_META"}}}
	}
	return &SubtreeListing{Rows: rows, Headers: headers, RootVisible: true, FiltersValid: true, CursorValid: true, Ended: true}, nil
}

func (r *ingestionSpaceReader) ReadCaptureSpaceKeys(_ context.Context, parents []uuid.UUID, maxKeys int) ([]uuid.UUID, error) {
	r.keyCalls++
	var keys []uuid.UUID
	if slices.Contains(parents, r.root) {
		if r.child != uuid.Nil {
			keys = append(keys, r.child)
		}
		keys = append(keys, r.children...)
	}
	return keys[:min(len(keys), maxKeys)], nil
}

func TestVCCapturePagesShallowSpacesWithinSharedBudget(t *testing.T) {
	for _, children := range []int{500, 999, 1000} {
		t.Run(fmt.Sprint(children), func(t *testing.T) {
			r := &ingestionSpaceReader{root: uuid.New(), children: make([]uuid.UUID, children)}
			for i := range r.children {
				r.children[i] = uuid.New()
			}
			service := VCIngestions{Reader: &SubtreeService{Repository: r}, Repository: r}
			capture := &ingestionCapture{remaining: ingestionNodeLimit}
			parents, err := service.ingestionSpaces(t.Context(), r.root, capture)
			if children == 1000 {
				require.ErrorIs(t, err, ErrVCIngestionLimit)
				require.Nil(t, parents)
				require.Len(t, r.visited, 1, "overflow stops before loading child profiles")
				require.Equal(t, 1, r.keyCalls)
				return
			}
			require.NoError(t, err)
			require.Equal(t, append([]uuid.UUID{r.root}, r.children...), parents)
			require.Len(t, capture.documents, children+1)
			require.Equal(t, ingestionNodeLimit-children-1, capture.remaining)
			require.Len(t, r.visited, 2, "materialize the root and child frontier once each")
			require.Equal(t, 2, r.keyCalls, "probe the full empty frontier together at the limit")
		})
	}
}

func TestVCIngestionDoesNotTraverseMetadataOnlyDescendants(t *testing.T) {
	r := &ingestionSpaceReader{root: uuid.New(), child: uuid.New()}
	s := VCIngestions{Reader: &SubtreeService{Repository: r}, Repository: r}
	capture := &ingestionCapture{remaining: ingestionNodeLimit}
	parents, err := s.ingestionSpaces(t.Context(), r.root, capture)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{r.root}, parents)
	require.Equal(t, []uuid.UUID{r.root, uuid.Nil}, r.visited)
	require.Len(t, capture.documents, 1)
	require.Equal(t, r.root, capture.documents[0].ID)
}

type revisionIngestionRepository struct {
	VCIngestionRepository
	job VCIngestionJob
}

func (r revisionIngestionRepository) ReadVCIngestion(context.Context, VCIngestionRef) (VCIngestionState, error) {
	return VCIngestionState{Job: r.job}, nil
}
func (revisionIngestionRepository) StartVCIngestion(context.Context, VCIngestionRef, VCIngestionJob) error {
	return nil
}
func (revisionIngestionRepository) ReadCapturePosts(_ context.Context, parents []uuid.UUID, _ int, _ *int) ([]PostPage, error) {
	pages := make([]PostPage, len(parents))
	for i := range pages {
		pages[i].Readable = true
	}
	return pages, nil
}

func TestVCLinkedInputIncludesSnapshotRevision(t *testing.T) {
	r := &ingestionSpaceReader{root: uuid.New(), child: uuid.New()}
	s := VCIngestions{Reader: &SubtreeService{Repository: r}, Repository: revisionIngestionRepository{
		VCIngestionRepository: r, job: VCIngestionJob{Type: "space", SourceID: &r.root},
	}}
	input, err := s.Input(t.Context(), VCIngestionRef{InvocationID: uuid.New(), AgentID: uuid.New()})
	require.NoError(t, err)
	raw, err := json.Marshal(input)
	require.NoError(t, err)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(raw, &wire))
	require.Regexp(t, "^[0-9a-f]{64}$", wire["knowledgeRevision"])
}

func TestVCSnapshotRevisionIsOrderedAndFramed(t *testing.T) {
	a := VCIngestionDocument{ID: uuid.New(), Type: "space", Title: "ab", Content: "c", Source: "alkemio://space/a"}
	b := VCIngestionDocument{ID: uuid.New(), Type: "post", Title: "post", Content: "answer", Source: "alkemio://post/b"}
	original := snapshotRevision([]VCIngestionDocument{a, b})
	require.Regexp(t, "^[0-9a-f]{64}$", original)
	require.Equal(t, original, snapshotRevision([]VCIngestionDocument{b, a}))
	for _, change := range []func(*VCIngestionDocument){
		func(d *VCIngestionDocument) { d.ID = uuid.New() },
		func(d *VCIngestionDocument) { d.Title, d.Content = "a", "bc" },
		func(d *VCIngestionDocument) { d.Content += "edited" },
		func(d *VCIngestionDocument) { d.Type = "post" },
		func(d *VCIngestionDocument) { d.Source += "changed" },
	} {
		changed := a
		change(&changed)
		require.NotEqual(t, original, snapshotRevision([]VCIngestionDocument{changed, b}))
	}
	require.NotEqual(t, original, snapshotRevision([]VCIngestionDocument{a}))
}

func TestVCCaptureLimitIsPermanent(t *testing.T) {
	capture := ingestionCapture{bytes: ingestionByteLimit}
	name := "x"
	header := &NodeHeader{ID: uuid.New(), Type: "post", DisplayName: &name, Privileges: []string{"READ"}, Details: NodeDetails{ReadFieldPrivileges: map[string]string{"description": "READ"}}}
	require.ErrorIs(t, capture.append(header), ErrVCIngestionLimit)
}

type limitIngestionRepository struct {
	VCIngestionRepository
	closeErr error
	closed   int
}

func (*limitIngestionRepository) ReadVCIngestion(context.Context, VCIngestionRef) (VCIngestionState, error) {
	return VCIngestionState{}, ErrVCIngestionLimit
}
func (r *limitIngestionRepository) AcceptVCIngestionCompletion(_ context.Context, c VCIngestionCompletion) error {
	if c.Failed {
		r.closed++
	}
	return r.closeErr
}

func TestVCPermanentInputRequiresDurableFailure(t *testing.T) {
	r := &limitIngestionRepository{closeErr: domain.ErrUnavailable}
	s := VCIngestions{Repository: r}
	ref := VCIngestionRef{InvocationID: uuid.New(), AgentID: uuid.New()}
	_, err := s.Input(t.Context(), ref)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	require.Equal(t, 1, r.closed)
	r.closeErr = nil
	_, err = s.Input(t.Context(), ref)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.Equal(t, 2, r.closed)
}

type budgetIngestionRepository struct {
	VCIngestionRepository
	ingestionReadScope
	source  uuid.UUID
	posts   []uuid.UUID
	budgets []int
}

func (*budgetIngestionRepository) ReadCaptureSpaceKeys(context.Context, []uuid.UUID, int) ([]uuid.UUID, error) {
	return nil, nil
}

func (r *budgetIngestionRepository) ReadCapturePosts(_ context.Context, _ []uuid.UUID, _ int, remaining *int) ([]PostPage, error) {
	r.budgets = append(r.budgets, *remaining)
	page := PostPage{Readable: true}
	i := len(r.budgets) - 1
	if i < len(r.posts) {
		// One readable post and 100 hidden keys still consume the same work budget.
		*remaining -= 101
		page.Rows = []*PostDocument{{ID: r.posts[i], Status: "published"}}
	}
	return []PostPage{page}, nil
}

func (r *budgetIngestionRepository) ReadSubtreePage(_ context.Context, _ SubtreeQuery, _ *uuid.UUID, _ *string, _ int) (*SubtreeListing, error) {
	headers := BootDocument{}
	for _, id := range r.posts {
		headers[id] = &NodeHeader{ID: id, Type: "post", Privileges: []string{"READ"}, Details: NodeDetails{ReadFieldPrivileges: map[string]string{"description": "READ"}}}
	}
	headers[r.source] = &NodeHeader{ID: r.source, Type: "knowledge_base", Privileges: []string{"READ"}}
	return &SubtreeListing{Rows: []uuid.UUID{r.source}, Headers: headers, RootVisible: true, FiltersValid: true, CursorValid: true, Ended: true}, nil
}

func TestVCCaptureSharesWorkAcrossFrontiers(t *testing.T) {
	r := &budgetIngestionRepository{source: uuid.New(), posts: []uuid.UUID{uuid.New(), uuid.New()}}
	service := VCIngestions{Repository: r, Reader: &SubtreeService{Repository: r}}
	documents, err := service.documents(t.Context(), r.source)
	require.NoError(t, err)
	require.Len(t, documents, 2)
	require.Equal(t, []int{999, 898, 797}, r.budgets, "the container and hidden keys on prior frontiers stay charged")
}

// A metadata-visible child still costs a key read even when no content is returned.
func TestVCCaptureChargesMetadataOnlySpace(t *testing.T) {
	r := &ingestionSpaceReader{root: uuid.New(), child: uuid.New()}
	service := VCIngestions{Reader: &SubtreeService{Repository: r}, Repository: r}
	capture := &ingestionCapture{remaining: 1}
	_, err := service.ingestionSpaces(t.Context(), r.root, capture)
	require.ErrorIs(t, err, ErrVCIngestionLimit)
	capture = &ingestionCapture{remaining: 2}
	parents, err := service.ingestionSpaces(t.Context(), r.root, capture)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{r.root}, parents)
	require.Zero(t, capture.remaining)
	require.Len(t, capture.documents, 1)
}
