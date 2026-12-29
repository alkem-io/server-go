package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/secretbox"
)

type searchIndexFixture struct {
	ranks   map[string][]SearchRank
	matched map[uuid.UUID][]string
	err     error
	asked   []SearchCriteria
}

func (*searchIndexFixture) ServesCurrent(context.Context) (bool, error) { return true, nil }

func (*searchIndexFixture) RankMessages(context.Context, MessageSearchQuery, []uuid.UUID) ([]MessageSearchHit, error) {
	return nil, nil
}

func (f *searchIndexFixture) Rank(_ context.Context, criteria SearchCriteria) ([]SearchRank, error) {
	f.asked = append(f.asked, criteria)
	return append([]SearchRank{}, f.ranks[criteria.Category]...), f.err
}

func (f *searchIndexFixture) Match(context.Context, SearchCriteria, []uuid.UUID) (map[uuid.UUID][]string, error) {
	return f.matched, f.err
}

type searchReadsFixture struct {
	verdicts map[uuid.UUID]SearchVerdict
	owner    *uuid.UUID
	members  []uuid.UUID
	err      error
	asked    [][2][]uuid.UUID
}

func (f *searchReadsFixture) SearchVisibility(_ context.Context, face, content []uuid.UUID, _ *uuid.UUID) (map[uuid.UUID]SearchVerdict, error) {
	f.asked = append(f.asked, [2][]uuid.UUID{face, content})
	return f.verdicts, f.err
}

func (f *searchReadsFixture) SearchStageOwner(context.Context, uuid.UUID) (*uuid.UUID, error) {
	return f.owner, f.err
}

func (f *searchReadsFixture) SearchScopeMembers(context.Context, uuid.UUID, []uuid.UUID) ([]uuid.UUID, error) {
	return f.members, f.err
}

func (f *searchReadsFixture) SearchTemplateCandidates(context.Context, []uuid.UUID, *uuid.UUID, []string) ([]MCPTemplateCandidate, error) {
	return nil, f.err
}

type searchReadScope struct{ BootRepository }

func (searchReadScope) WithReadScope(ctx context.Context, fn func(context.Context) error) error {
	return fn(ctx)
}

// searchFaces answers every asked id with a visible face of that id.
type searchFaces struct{ SubtreeRepository }

func (searchFaces) WithReadScope(ctx context.Context, fn func(context.Context) error) error {
	return fn(ctx)
}

func (searchFaces) ReadSubtreePage(_ context.Context, query SubtreeQuery, _ *uuid.UUID, _ *string, _ int) (*SubtreeListing, error) {
	headers := BootDocument{}
	for _, id := range append(query.IDs, query.Actors...) {
		headers[id] = &NodeHeader{ID: id, Type: "post", Privileges: []string{"READ"}}
	}
	return &SubtreeListing{Headers: headers}, nil
}

var seededSearchCategories = [][2]string{
	{"spaces", `{"type_set":[{"kinds":["space"],"position":"any","entity_type":"space"}]}`},
	{"collaboration-tools", `{"type_set":[{"kinds":["text"],"position":"callout","entity_type":"post"}]}`},
	{"framings", `{"type_set":[{"kinds":["excalidraw"],"position":"callout","entity_type":"document"}]}`},
	{"contributions", `{"type_set":[{"kinds":["text"],"position":"response","entity_type":"post"},{"kinds":["excalidraw"],"position":"response","entity_type":"document"}]}`},
	{"contributors", `{"type_set":[{"kinds":[],"position":"any","entity_type":"user"},{"kinds":[],"position":"any","entity_type":"organization"}]}`},
}

func searchFixture(t *testing.T) (*SearchService, *searchIndexFixture, *searchReadsFixture) {
	t.Helper()
	declarations, err := NewSearchDeclarations(seededSearchCategories, nil,
		map[string][]string{"space": {"space", "post"}, "post": {"post", "document"}, "account": {"space"}})
	require.NoError(t, err)
	key, err := secretbox.NewKey(MCPCursorKeyVersion, make([]byte, 32))
	require.NoError(t, err)
	index, reads := &searchIndexFixture{ranks: map[string][]SearchRank{}}, &searchReadsFixture{verdicts: map[uuid.UUID]SearchVerdict{}}
	return &SearchService{Index: index, Reads: reads, Declarations: declarations, CursorKey: key,
		Boot: &BootService{Repository: searchReadScope{}, Reader: &SubtreeService{Repository: searchFaces{}}}}, index, reads
}

func searchAs(actor uuid.UUID) context.Context {
	return WithActor(context.Background(), ActorContext{Requester: actor, Effective: actor})
}

func TestSearchDeclarationsDeriveTiersFromTheSeededRows(t *testing.T) {
	s, _, _ := searchFixture(t)
	names := make([]string, 0, len(s.Declarations.Categories))
	for _, c := range s.Declarations.Categories {
		names = append(names, fmt.Sprintf("%s face=%t members=%t spaces=%t", c.Name, c.Face, c.Members, c.Spaces))
	}
	require.Equal(t, []string{"SPACES face=true members=false spaces=true", "COLLABORATION_TOOLS face=false members=false spaces=false",
		"FRAMINGS face=false members=false spaces=false", "CONTRIBUTIONS face=false members=false spaces=false",
		"CONTRIBUTORS face=true members=true spaces=false"}, names)
	require.Equal(t, []string{"space", "post", "document", "user", "organization"}, s.Declarations.Indexed)
	_, err := NewSearchDeclarations([][2]string{{"broken", `{}`}}, nil, nil)
	require.ErrorContains(t, err, "broken")
}

func TestMCPContentOrdersSeededBucketsByTheirTuples(t *testing.T) {
	s, _, _ := searchFixture(t)
	for i := range s.Declarations.Categories {
		s.Declarations.Categories[i].Name = fmt.Sprintf("category-%d", i)
	}
	terms, buckets, err := s.MCPContent(searchAs(uuid.New()), "one two three four five six", 0.5)
	require.NoError(t, err)
	require.Equal(t, []string{"one", "two", "three", "four", "five"}, terms)
	names := make([]string, len(buckets))
	for i, bucket := range buckets {
		names[i] = bucket.Category
	}
	require.Equal(t, []string{"category-0", "category-1", "category-3", "category-2", "category-4"}, names)
}

func TestSearchValidatesBeforeReachingTheIndex(t *testing.T) {
	s, index, _ := searchFixture(t)
	ctx := searchAs(uuid.New())
	long := strings.Repeat("é", 129)
	for _, req := range []SearchRequest{
		{Size: 4},
		{Terms: []string{"a", "b", "c", "d", "e", "f"}, Size: 1},
		{Terms: []string{" "}, Size: 4},
		{Terms: []string{long}, Size: 4},
		{Terms: []string{"term"}, Types: []string{"INVALID"}, Size: 4},
		{Terms: []string{"term"}, Categories: []string{"SPACES", "SPACES"}, Size: 4},
		{Terms: []string{"term"}, Categories: []string{"ACTORS"}, Size: 4},
		{Terms: []string{"term"}, Size: 0},
		{Terms: []string{"term"}, Categories: []string{"SPACES"}, Cursors: map[string]string{"CONTRIBUTORS": "x"}, Size: 4},
		{Terms: []string{"term"}, Cursors: map[string]string{"SPACES": "invalid"}, Size: 4},
	} {
		_, err := s.Search(ctx, req)
		require.ErrorIs(t, err, domain.ErrInvalid, "%+v", req)
	}
	_, err := s.Search(ctx, SearchRequest{Terms: []string{strings.Repeat("é", 128)}, Size: 8})
	require.NoError(t, err, "128 characters are accepted")
	require.Len(t, index.asked, 5)
	s.Index = nil
	_, err = s.Search(ctx, SearchRequest{Terms: []string{"term"}, Size: 4})
	require.ErrorIs(t, err, domain.ErrUnavailable, "search off answers unavailable after validating")
}

// A size above a bucket's maximum is never refused (#237 A-L25): every requested bucket gets a full page of
// SearchBucketLimit and a cursor while readable hits remain, and the cursor reaches the rest once; nine per bucket over the
// five buckets, refused under the old 40 in all, is served.
func TestSearchSizeAboveTheBucketMaximumIsAFullPage(t *testing.T) {
	s, index, reads := searchFixture(t)
	ranks := make([]SearchRank, 600)
	for i := range ranks {
		ranks[i] = SearchRank{ID: uuid.New(), Score: float64(len(ranks) - i)}
		reads.verdicts[ranks[i].ID] = SearchVerdict{Visible: true}
	}
	index.ranks["SPACES"] = ranks
	ctx := searchAs(uuid.New())
	for _, size := range []int{501, 5000, int(^uint(0) >> 1)} {
		buckets, err := s.Search(ctx, SearchRequest{Terms: []string{"term"}, Categories: []string{"SPACES"}, Size: size})
		require.NoError(t, err, "size %d", size)
		require.Len(t, buckets[0].Hits, SearchBucketLimit, "size %d is a full page of the maximum", size)
		require.NotNil(t, buckets[0].Cursor)
	}
	first, err := s.Search(ctx, SearchRequest{Terms: []string{"term"}, Categories: []string{"SPACES"}, Size: 5000})
	require.NoError(t, err)
	rest, err := s.Search(ctx, SearchRequest{Terms: []string{"term"}, Categories: []string{"SPACES"}, Size: 5000,
		Cursors: map[string]string{"SPACES": *first[0].Cursor}})
	require.NoError(t, err)
	require.Len(t, rest[0].Hits, len(ranks)-SearchBucketLimit)
	require.Nil(t, rest[0].Cursor, "no cursor after the last readable hit")
	seen := map[uuid.UUID]bool{}
	for _, hit := range append(first[0].Hits, rest[0].Hits...) {
		require.False(t, seen[hit.ID], "a hit is served once")
		seen[hit.ID] = true
	}
	require.Len(t, seen, len(ranks))
	_, err = s.Search(ctx, SearchRequest{Terms: []string{"term"}, Size: 9})
	require.NoError(t, err, "nine per bucket over all five")
	_, content, err := s.MCPContent(ctx, "term", 5000)
	require.NoError(t, err)
	require.Len(t, content[0].Hits, SearchBucketLimit, "search_content's limit above the old 8 per bucket is a full page of the maximum")
}

func TestSearchReadFailuresDoNotBecomeEmptyResults(t *testing.T) {
	s, index, reads := searchFixture(t)
	req := SearchRequest{Terms: []string{"term"}, Categories: []string{"SPACES"}, Size: 1}
	failure := errors.New("unavailable dependency")
	index.err = failure
	result, err := s.Search(searchAs(uuid.New()), req)
	require.Nil(t, result)
	require.ErrorIs(t, err, failure)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	index.err, index.ranks["SPACES"] = nil, []SearchRank{{ID: uuid.New()}}
	reads.err = failure
	result, err = s.Search(searchAs(uuid.New()), req)
	require.Nil(t, result)
	require.ErrorIs(t, err, failure)
}

func TestSearchPagesOverTheReadableOnly(t *testing.T) {
	s, index, reads := searchFixture(t)
	space := uuid.New()
	var readable []uuid.UUID
	for i := range 1000 {
		id := uuid.New()
		index.ranks["COLLABORATION_TOOLS"] = append(index.ranks["COLLABORATION_TOOLS"], SearchRank{ID: id, Score: float64(2000 - i)})
		if i%300 == 7 {
			readable = append(readable, id)
			reads.verdicts[id] = SearchVerdict{Visible: true, Space: &space}
		}
	}
	index.matched = map[uuid.UUID][]string{readable[0]: {"term"}}
	actor := uuid.New()
	req := SearchRequest{Terms: []string{"term"}, Categories: []string{"COLLABORATION_TOOLS"}, Size: 3, Count: true}
	page, err := s.Search(searchAs(actor), req)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, new(4), page[0].Total)
	require.NotNil(t, page[0].Cursor, "a fourth readable entry remains")
	require.Equal(t, []float64{1, 0.5, 1.0 / 3}, []float64{page[0].Hits[0].Score, page[0].Hits[1].Score, page[0].Hits[2].Score})
	require.Equal(t, []string{"term"}, page[0].Hits[0].Matched)
	require.Equal(t, &space, page[0].Hits[0].Space)
	require.NotNil(t, page[0].Faces[readable[0]])
	require.Empty(t, reads.asked[0][0], "content candidates are judged as content")
	require.Len(t, reads.asked[0][1], 1000)

	req.Cursors = map[string]string{"COLLABORATION_TOOLS": *page[0].Cursor}
	next, err := s.Search(searchAs(actor), req)
	require.NoError(t, err)
	require.Len(t, next[0].Hits, 1)
	require.Equal(t, readable[3], next[0].Hits[0].ID)
	require.Equal(t, 0.25, next[0].Hits[0].Score, "scores continue across pages")
	require.Nil(t, next[0].Cursor, "no cursor once no readable entry remains")

	req.Size, req.Cursors = 4, nil
	whole, err := s.Search(searchAs(actor), req)
	require.NoError(t, err)
	require.Len(t, whole[0].Hits, 4)
	require.Nil(t, whole[0].Cursor, "a page holding every readable entry has no cursor")
	for _, hit := range whole[0].Hits {
		require.Less(t, hit.Score, 1.01, "the index's own score is never returned")
	}
}

func TestSearchCursorIsBoundToItsRequest(t *testing.T) {
	s, index, reads := searchFixture(t)
	scope, stage := uuid.New(), uuid.New()
	for range 3 {
		id := uuid.New()
		index.ranks["SPACES"] = append(index.ranks["SPACES"], SearchRank{ID: id, Score: 1})
		reads.verdicts[id] = SearchVerdict{Visible: true}
	}
	actor := uuid.New()
	req := SearchRequest{Terms: []string{"term"}, Categories: []string{"SPACES", "FRAMINGS"}, Size: 1}
	page, err := s.Search(searchAs(actor), req)
	require.NoError(t, err)
	cursor := *page[0].Cursor
	req.Cursors = map[string]string{"SPACES": cursor}
	_, err = s.Search(searchAs(actor), req)
	require.NoError(t, err)
	for name, changed := range map[string]func(*SearchRequest){
		"category": func(r *SearchRequest) { r.Cursors = map[string]string{"FRAMINGS": cursor} },
		"terms":    func(r *SearchRequest) { r.Terms = []string{"other"} },
		"scope":    func(r *SearchRequest) { r.Scope = &scope },
		"stage":    func(r *SearchRequest) { r.Stage = &stage },
		"types":    func(r *SearchRequest) { r.Types = []string{"SPACE"} },
		"altered":  func(r *SearchRequest) { r.Cursors = map[string]string{"SPACES": cursor[:len(cursor)-2] + "AA"} },
	} {
		other := req
		changed(&other)
		_, err := s.Search(searchAs(actor), other)
		require.ErrorIs(t, err, domain.ErrInvalid, name)
	}
	_, err = s.Search(searchAs(uuid.New()), req)
	require.ErrorIs(t, err, domain.ErrInvalid, "another actor")
}

func TestSearchHiddenScopeOrStageAnswersWithoutTheIndex(t *testing.T) {
	s, index, reads := searchFixture(t)
	scope, stage, owner := uuid.New(), uuid.New(), uuid.New()
	req := SearchRequest{Terms: []string{"term"}, Size: 2, Count: true}
	for name, setup := range map[string]func(){
		"hidden scope":       func() { req.Scope, reads.verdicts[scope] = &scope, SearchVerdict{Type: "space"} },
		"scope not a space":  func() { req.Scope, reads.verdicts[scope] = &scope, SearchVerdict{Visible: true, Type: "post"} },
		"missing stage":      func() { req.Stage, reads.owner = &stage, nil },
		"hidden stage owner": func() { req.Stage, reads.owner, reads.verdicts[owner] = &stage, &owner, SearchVerdict{Type: "post"} },
	} {
		req.Scope, req.Stage, reads.verdicts = nil, nil, map[uuid.UUID]SearchVerdict{}
		setup()
		buckets, err := s.Search(searchAs(uuid.New()), req)
		require.NoError(t, err, name)
		require.Len(t, buckets, 5, name)
		for _, b := range buckets {
			require.Empty(t, b.Hits, name)
			require.Nil(t, b.Cursor, name)
			require.Equal(t, new(0), b.Total, "a scope the caller cannot read counts as an empty one: "+name)
		}
		require.Empty(t, index.asked, name)
	}
}

func TestSearchScopeSelectsContentByAncestryAndActorsByMembership(t *testing.T) {
	s, index, reads := searchFixture(t)
	scope, stage, owner, member, stranger := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	reads.verdicts = map[uuid.UUID]SearchVerdict{scope: {Visible: true, Type: "space"}, owner: {Visible: true, Type: "post"},
		member: {Visible: true}, stranger: {Visible: true}}
	reads.owner, reads.members = &owner, []uuid.UUID{member}
	index.ranks["CONTRIBUTORS"] = []SearchRank{{ID: stranger, Score: 2}, {ID: member, Score: 1}}
	buckets, err := s.Search(searchAs(uuid.New()), SearchRequest{Terms: []string{"term"}, Scope: &scope, Stage: &stage, Types: []string{"SUBSPACE"},
		Categories: []string{"SPACES", "FRAMINGS", "CONTRIBUTORS"}, Size: 4, Count: true})
	require.NoError(t, err)
	require.Equal(t, []SearchCriteria{
		{Terms: []string{"term"}, Scope: &scope, Types: []string{"SUBSPACE"}, Category: "SPACES", Tuples: s.Declarations.Categories[0].Tuples},
		{Terms: []string{"term"}, Scope: &scope, Stage: &stage, Category: "FRAMINGS", Tuples: s.Declarations.Categories[2].Tuples},
		{Terms: []string{"term"}, Category: "CONTRIBUTORS", Tuples: s.Declarations.Categories[4].Tuples},
	}, index.asked)
	require.Len(t, buckets[2].Hits, 1)
	require.Equal(t, member, buckets[2].Hits[0].ID)
	require.Equal(t, 1.0, buckets[2].Hits[0].Score)
	require.Equal(t, new(1), buckets[2].Total, "a scoped bucket counts the scope's members the caller may read, not every match")
}

// hungIndex answers only when its caller gives up, as a cluster that accepts a connection and never answers; it notes
// whether the context it is asked under carries a deadline.
type hungIndex struct {
	searchIndexFixture
	deadline bool
}

func (h *hungIndex) Rank(ctx context.Context, _ SearchCriteria) ([]SearchRank, error) {
	_, h.deadline = ctx.Deadline()
	<-ctx.Done()
	return nil, ctx.Err()
}

// A hung index holds the request as long as its caller waits and no longer: the search adds no deadline of its own (#237
// A-O07 removes its five seconds).
func TestSearchHungIndexHoldsTheRequestAsLongAsItsCaller(t *testing.T) {
	s, _, reads := searchFixture(t)
	index := &hungIndex{}
	s.Index = index
	caller, cancel := context.WithCancel(searchAs(uuid.New()))
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	_, err := s.Search(caller, SearchRequest{Terms: []string{"term"}, Size: 4})
	require.ErrorIs(t, err, domain.ErrUnavailable)
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, time.Since(start), time.Second)
	require.False(t, index.deadline, "the index is asked under the caller's context, no deadline added")
	require.Empty(t, reads.asked, "no database read is open while the index is asked")
}

// TestSearchBeyondItsSlotsWaitsAsLongAsItsCaller: with every slot taken by running searches, one more waits until its caller
// gives up and asks neither the index nor the database; a slot that frees lets the next search run.
func TestSearchBeyondItsSlotsWaitsAsLongAsItsCaller(t *testing.T) {
	s, index, reads := searchFixture(t)
	require.NoError(t, searchSlots.Acquire(t.Context(), 8))
	held := int64(8)
	defer func() { searchSlots.Release(held) }()
	scope := uuid.New()
	caller, cancel := context.WithTimeout(searchAs(uuid.New()), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := s.Search(caller, SearchRequest{Terms: []string{"term"}, Scope: &scope, Size: 4})
	require.ErrorIs(t, err, domain.ErrUnavailable)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), time.Second)
	require.Empty(t, index.asked, "the index is not asked")
	require.Empty(t, reads.asked, "the database is not asked")
	searchSlots.Release(1)
	held--
	_, err = s.Search(searchAs(uuid.New()), SearchRequest{Terms: []string{"term"}, Size: 4})
	require.NoError(t, err)
	require.True(t, searchSlots.TryAcquire(1), "the search gave its slot back")
	held++
	require.False(t, searchSlots.TryAcquire(1), "eight slots, no more")
}

func TestSearchReadsThatFailFailTheRequest(t *testing.T) {
	s, index, reads := searchFixture(t)
	scope, failure := uuid.New(), errors.New("database unreachable")
	reads.err = failure
	_, err := s.Search(searchAs(uuid.New()), SearchRequest{Terms: []string{"term"}, Scope: &scope, Size: 4})
	require.ErrorIs(t, err, failure, "the scope's verdict")
	reads.err = nil
	id := uuid.New()
	index.ranks["SPACES"], reads.verdicts[id] = []SearchRank{{ID: id, Score: 1}}, SearchVerdict{Visible: true}
	reads.verdicts[scope] = SearchVerdict{Visible: true, Type: "space"}
	reads.err = nil
	index.err = nil
	s.Index = &matchFails{searchIndexFixture: index, err: failure}
	_, err = s.Search(searchAs(uuid.New()), SearchRequest{Terms: []string{"term"}, Categories: []string{"SPACES"}, Size: 4})
	require.ErrorIs(t, err, failure, "the highlight query")
	require.ErrorIs(t, err, domain.ErrUnavailable)
}

type matchFails struct {
	*searchIndexFixture
	err error
}

func (m *matchFails) Match(context.Context, SearchCriteria, []uuid.UUID) (map[uuid.UUID][]string, error) {
	return nil, m.err
}
