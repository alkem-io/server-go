package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/sync/semaphore"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/secretbox"
)

// SearchRankLimit is how many candidates a bucket examines: nothing ranked lower is looked at.
const SearchRankLimit = 1000

const searchResultLimit = 40

// searchDeadline bounds all the index work of one request: a person waits for it.
var searchDeadline = 5 * time.Second

// searchSlots is how many searches one core evaluates at once: the root is anonymous and one request costs five ranking
// queries and a verdict over up to 5,000 candidates, so a flood would otherwise take the database connections (a quarter
// of the default 32 is left to search) and Elasticsearch capacity every other request shares. Beyond it a request waits
// as long as for its index work, then is refused as unavailable.
var searchSlots = semaphore.NewWeighted(8)

// SearchTuple is one entry of a seeded category's type set.
type SearchTuple struct {
	EntityType string   `json:"entity_type"`
	Kinds      []string `json:"kinds"`
	Position   string   `json:"position"`
}

// SearchCategory is a seeded search category under its wire name (the seeded value in upper case, '-' written '_').
// Face: every tuple ignores position (spaces, actors), judged at the face tier. Members: no type of the set lives under a
// space, so a scope selects by its entry role. Spaces: every tuple is a space, so the types filter narrows it.
type SearchCategory struct {
	Name                  string
	Tuples                []SearchTuple
	Face, Members, Spaces bool
}

type SearchTypeRule struct{ Excluded, ServiceProfileExcluded bool }

// SearchDeclarations are the seeded categories in their order and the types' search listing exclusions, read once when
// core builds search: they change only with a deployment. Indexed lists the entity types the categories name.
type SearchDeclarations struct {
	Categories []SearchCategory
	Types      map[string]SearchTypeRule
	Indexed    []string
}

// NewSearchDeclarations decodes the declarations as stored: each category's value and settings in seeded order, the
// exclusions, and the declared child types by parent type.
func NewSearchDeclarations(categories [][2]string, types map[string]SearchTypeRule, children map[string][]string) (SearchDeclarations, error) {
	under := map[string]bool{}
	for next := children["space"]; len(next) > 0; next = next[1:] {
		if !under[next[0]] {
			under[next[0]] = true
			next = append(next, children[next[0]]...)
		}
	}
	d := SearchDeclarations{Types: types}
	for _, row := range categories {
		var settings struct {
			TypeSet []SearchTuple `json:"type_set"`
		}
		if err := json.Unmarshal([]byte(row[1]), &settings); err != nil || len(settings.TypeSet) == 0 {
			return d, fmt.Errorf("search category %s has no type set", row[0])
		}
		c := SearchCategory{Name: strings.ToUpper(strings.ReplaceAll(row[0], "-", "_")), Tuples: settings.TypeSet, Face: true, Members: true, Spaces: true}
		for _, t := range c.Tuples {
			c.Face, c.Members, c.Spaces = c.Face && t.Position == "any", c.Members && !under[t.EntityType], c.Spaces && t.EntityType == "space"
			if !slices.Contains(d.Indexed, t.EntityType) {
				d.Indexed = append(d.Indexed, t.EntityType)
			}
		}
		d.Categories = append(d.Categories, c)
	}
	return d, nil
}

// SearchCriteria is what one bucket's ranking asks, and with Category what its cursor is bound to.
type SearchCriteria struct {
	Terms        []string
	Scope, Stage *uuid.UUID
	Types        []string
	Category     string
	Tuples       []SearchTuple `json:"-"`
}

type SearchRequest struct {
	Terms        []string
	Scope, Stage *uuid.UUID
	Types        []string
	Categories   []string
	Size         int
	Cursors      map[string]string
	Count        bool
	Selection    SpaceSelection
}

// SearchRank is the index's own order of a candidate; it lives only inside a sealed cursor, never in an answer.
type SearchRank struct {
	ID    uuid.UUID `json:"id"`
	Score float64   `json:"score"`
}

// SearchHit is one returned entry; its Score is 1 divided by its position among the bucket's entries the caller may read.
type SearchHit struct {
	ID                uuid.UUID
	Score             float64
	Matched           []string
	Space, ParentPost *uuid.UUID
}

type SearchBucket struct {
	Category string
	Total    *int
	Cursor   *string
	Hits     []SearchHit
	Faces    BootDocument
}

// SearchVerdict is a candidate's admission; for content also its entity type, nearest space and containing callout.
type SearchVerdict struct {
	Visible           bool
	Type              string
	Space, ParentPost *uuid.UUID
}

type SearchIndex interface {
	MessageSearchIndex
	Rank(context.Context, SearchCriteria) ([]SearchRank, error)
	Match(context.Context, SearchCriteria, []uuid.UUID) (map[uuid.UUID][]string, error)
}

type SearchReads interface {
	SearchVisibility(ctx context.Context, face, content []uuid.UUID, scope *uuid.UUID) (map[uuid.UUID]SearchVerdict, error)
	SearchStageOwner(ctx context.Context, stage uuid.UUID) (*uuid.UUID, error)
	SearchScopeMembers(ctx context.Context, scope uuid.UUID, actors []uuid.UUID) ([]uuid.UUID, error)
	SearchTemplateCandidates(context.Context, []uuid.UUID, *uuid.UUID, []string) ([]MCPTemplateCandidate, error)
}

type SearchService struct {
	Index        SearchIndex
	Reads        SearchReads
	Declarations SearchDeclarations
	Boot         *BootService
	CursorKey    secretbox.Key
}

type searchBucket struct {
	category SearchCategory
	position mcpCursor[SearchRank]
	resume   bool
	ranks    []SearchRank
}

// Search answers one bucket per requested category in seeded order. Every candidate is filtered by the database verdict
// as the requesting actor, and a bucket pages over what that actor may read only.
func (s *SearchService) Search(ctx context.Context, req SearchRequest) ([]SearchBucket, error) {
	buckets, err := s.open(ctx, &req)
	if err != nil {
		return nil, err
	}
	release, err := s.acquireSearch(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if req.Scope != nil || req.Stage != nil {
		readable, err := s.readable(ctx, req.Scope, req.Stage)
		if err != nil {
			return nil, err
		}
		if !readable {
			return emptySearch(buckets, req.Count), nil
		}
	}
	ictx, cancel := context.WithTimeout(ctx, searchDeadline)
	defer cancel()
	for i := range buckets {
		if buckets[i].ranks, err = s.Index.Rank(ictx, buckets[i].category.query(req)); err != nil {
			return nil, fmt.Errorf("search ranks: %w: %w", domain.ErrUnavailable, err)
		}
	}
	answer, hits, err := s.page(ctx, req, buckets)
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		return answer, nil
	}
	matched, err := s.Index.Match(ictx, SearchCriteria{Terms: req.Terms}, hits)
	if err != nil {
		return nil, fmt.Errorf("search highlights: %w: %w", domain.ErrUnavailable, err)
	}
	for i := range answer {
		for j := range answer[i].Hits {
			answer[i].Hits[j].Matched = append(answer[i].Hits[j].Matched, matched[answer[i].Hits[j].ID]...)
		}
	}
	return answer, nil
}

// query is the category's ranking: a scope by ancestry unless the set is selected by membership, the stage on content
// only, and restricts candidates to the selected types applicable to the bucket.
func (c SearchCategory) query(req SearchRequest) SearchCriteria {
	query := SearchCriteria{Terms: req.Terms, Category: c.Name, Tuples: c.selectTypes(req.Types)}
	if !c.Members {
		query.Scope = req.Scope
	}
	if !c.Face {
		query.Stage = req.Stage
	}
	if c.Spaces {
		query.Types = slices.DeleteFunc(slices.Clone(req.Types), func(typ string) bool { return typ != "SPACE" && typ != "SUBSPACE" })
	}
	return query
}

// open validates the request and opens each cursor under the bucket it arrives for.
func (s *SearchService) open(ctx context.Context, req *SearchRequest) ([]searchBucket, error) {
	terms := searchTerms(req.Terms)
	if terms == nil || slices.ContainsFunc(req.Types, func(typ string) bool { _, ok := searchTypes[typ]; return !ok }) {
		return nil, domain.ErrInvalid
	}
	req.Terms, req.Types = terms, slices.Compact(slices.Sorted(slices.Values(req.Types)))
	requested := s.Declarations.Categories
	if len(req.Categories) != 0 { // an unknown or repeated name leaves fewer than were asked
		requested = slices.DeleteFunc(slices.Clone(requested), func(c SearchCategory) bool { return !slices.Contains(req.Categories, c.Name) })
		if len(requested) != len(req.Categories) {
			return nil, domain.ErrInvalid
		}
	}
	if req.Size < 1 || req.Size > searchResultLimit || req.Size*len(requested) > searchResultLimit {
		return nil, domain.ErrInvalid
	}
	buckets, opened := make([]searchBucket, len(requested)), 0
	for i, c := range requested {
		var cursor *string
		if value, ok := req.Cursors[c.Name]; ok {
			cursor, opened = &value, opened+1
		}
		binding := SearchCriteria{Terms: req.Terms, Scope: req.Scope, Stage: req.Stage, Types: req.Types, Category: c.Name}
		position, err := mcpPosition[SearchRank](ctx, s.CursorKey, cursor, binding)
		if err != nil {
			return nil, err
		}
		buckets[i] = searchBucket{category: c, position: position, resume: cursor != nil}
	}
	if opened != len(req.Cursors) { // a cursor for a category that is not requested
		return nil, domain.ErrInvalid
	}
	return buckets, nil
}

// searchTerms are the terms trimmed; nil unless there are 1 to 5, each of 1 to 128 characters.
func searchTerms(terms []string) []string {
	if len(terms) < 1 || len(terms) > 5 {
		return nil
	}
	out := make([]string, len(terms))
	for i, term := range terms {
		if out[i] = strings.TrimSpace(term); out[i] == "" || utf8.RuneCountInString(out[i]) > 128 {
			return nil
		}
	}
	return out
}

// readable judges the scope space and the stage's owner as a content hit is judged, before the index is asked: a missing,
// foreign or hidden one answers as one without matches.
func (s *SearchService) readable(ctx context.Context, scope, stage *uuid.UUID) (bool, error) {
	var targets []uuid.UUID
	if scope != nil {
		targets = append(targets, *scope)
	}
	if stage != nil {
		owner, err := s.Reads.SearchStageOwner(ctx, *stage)
		if err != nil || owner == nil {
			return false, err
		}
		targets = append(targets, *owner)
	}
	verdicts, err := s.Reads.SearchVisibility(ctx, nil, targets, nil)
	if err != nil || scope != nil && verdicts[*scope].Type != "space" {
		return false, err
	}
	return !slices.ContainsFunc(targets, func(id uuid.UUID) bool { return !verdicts[id].Visible }), nil
}

// page runs the one verdict over every bucket's candidates, keeps each bucket's readable ones in rank order and renders
// the page through one face read. It returns the page's hit ids for the highlight query.
func (s *SearchService) page(ctx context.Context, req SearchRequest, buckets []searchBucket) ([]SearchBucket, []uuid.UUID, error) {
	answer := emptySearch(buckets, req.Count)
	var hits []uuid.UUID
	err := s.Boot.Repository.WithReadScope(ctx, func(ctx context.Context) error {
		verdicts, members, err := s.verdicts(ctx, req.Scope, buckets)
		if err != nil {
			return err
		}
		var actors, resources []uuid.UUID
		for i, b := range buckets {
			answer[i] = b.page(req, verdicts, members)
			for _, hit := range answer[i].Hits {
				hits = append(hits, hit.ID)
				if b.category.Members {
					actors = append(actors, hit.ID)
				} else {
					resources = append(resources, hit.ID)
				}
				for _, ref := range []*uuid.UUID{hit.Space, hit.ParentPost} {
					if ref != nil {
						resources = append(resources, *ref)
					}
				}
			}
		}
		if len(hits) == 0 {
			return nil
		}
		faces, err := s.Boot.Faces(ctx, actors, resources, req.Selection)
		if err == nil { // a post or document hit answers its selected face fields as node(id) does
			err = s.Boot.Reader.LoadFaces(ctx, faces, req.Selection)
		}
		for i := range answer {
			answer[i].Faces = faces
		}
		return err
	})
	return answer, hits, err
}

// verdicts answers every candidate of every bucket in one evaluation. With a scope it also returns the scope's entry-role
// holders among the readable candidates of the buckets a scope selects by membership; nil without a scope.
func (s *SearchService) verdicts(ctx context.Context, scope *uuid.UUID, buckets []searchBucket) (map[uuid.UUID]SearchVerdict, []uuid.UUID, error) {
	var face, content []uuid.UUID
	for _, b := range buckets {
		for _, rank := range b.ranks {
			if b.category.Face {
				face = append(face, rank.ID)
			} else {
				content = append(content, rank.ID)
			}
		}
	}
	verdicts, err := s.Reads.SearchVisibility(ctx, face, content, scope)
	if err != nil || scope == nil {
		return verdicts, nil, err
	}
	actors := []uuid.UUID{}
	for _, b := range buckets {
		for _, rank := range b.ranks {
			if b.category.Members && verdicts[rank.ID].Visible {
				actors = append(actors, rank.ID)
			}
		}
	}
	if len(actors) == 0 {
		return verdicts, actors, nil
	}
	members, err := s.Reads.SearchScopeMembers(ctx, *scope, actors)
	return verdicts, append([]uuid.UUID{}, members...), err
}

// page is the bucket's readable candidates after its cursor, at most size, with a cursor while readable ones remain.
func (b searchBucket) page(req SearchRequest, verdicts map[uuid.UUID]SearchVerdict, members []uuid.UUID) SearchBucket {
	out := SearchBucket{Category: b.category.Name, Hits: []SearchHit{}, Faces: BootDocument{}}
	readable := slices.DeleteFunc(b.ranks, func(rank SearchRank) bool {
		return !verdicts[rank.ID].Visible || members != nil && b.category.Members && !slices.Contains(members, rank.ID)
	})
	if req.Count {
		out.Total = new(len(readable))
	}
	first := 0
	if b.resume {
		after := b.position.After
		first = sort.Search(len(readable), func(i int) bool {
			rank := readable[i]
			return rank.Score < after.Score || rank.Score == after.Score && bytes.Compare(rank.ID[:], after.ID[:]) < 0
		})
	}
	last := min(first+req.Size, len(readable))
	for j, rank := range readable[first:last] {
		v := verdicts[rank.ID]
		out.Hits = append(out.Hits, SearchHit{ID: rank.ID, Score: 1 / float64(first+j+1), Matched: []string{}, Space: v.Space, ParentPost: v.ParentPost})
	}
	if last < len(readable) {
		b.position.After = readable[last-1]
		out.Cursor = b.position.encode()
	}
	return out
}

func (s *SearchService) acquireSearch(ctx context.Context) (func(), error) {
	if s == nil || s.Index == nil {
		return nil, domain.ErrUnavailable
	}
	wait, stop := context.WithTimeout(ctx, searchDeadline)
	defer stop()
	if err := searchSlots.Acquire(wait, 1); err != nil {
		return nil, fmt.Errorf("search slots: %w: %w", domain.ErrUnavailable, err)
	}
	return func() { searchSlots.Release(1) }, nil
}

// emptySearch answers every bucket empty. A count asked for is 0, as for a readable scope that matches nothing, so a
// scope or stage the caller cannot read answers as one that is empty.
func emptySearch(buckets []searchBucket, count bool) []SearchBucket {
	answer := make([]SearchBucket, len(buckets))
	for i, b := range buckets {
		answer[i] = SearchBucket{Category: b.category.Name, Hits: []SearchHit{}, Faces: BootDocument{}}
		if count {
			answer[i].Total = new(0)
		}
	}
	return answer
}
