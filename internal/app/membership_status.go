package app

import (
	"cmp"
	"context"
	"slices"
	"sync"

	"github.com/google/uuid"
)

// ViewerOpenRequests are the viewer's own open requests by resource (newest), with the space entry role.
type ViewerOpenRequests struct {
	EntryRole  string
	EntryRoles map[uuid.UUID]string
	Roles      map[uuid.UUID][]string
	IDs        map[uuid.UUID]uuid.UUID
	Kinds      map[uuid.UUID]string
	Summaries  map[uuid.UUID]*MembershipRequestRecord
}

// PageMembership is the viewer's standing and optional request summary from the page read.
type PageMembership struct {
	Status          string
	Request         *MembershipRequestRecord
	RequestSelected bool
	RequestID       uuid.UUID // the viewer's open request on the face, uuid.Nil when it has none
	Views           bool      // the face's selection asks its request or joining preview: its view is loaded with those of its page's other faces
}

// ViewerMemo holds one read scope's open requests and views for all its spaces.
type ViewerMemo struct {
	mu       sync.Mutex
	requests *ViewerOpenRequests
	view     *RequestViews
	carried  map[uuid.UUID]*RequestView // the views of the requests the page's faces carry, loaded together
	pending  *PendingMemberships
}

type ViewerMemoKey struct{}

func operationMemo(ctx context.Context) *ViewerMemo {
	if memo, ok := ctx.Value(ViewerMemoKey{}).(*ViewerMemo); ok {
		return memo
	}
	return &ViewerMemo{}
}

// MembershipStatus is the viewer's standing on a space: MEMBER holding the entry role, else INVITED or APPLIED
// with an open request of its own, else NONE.
func (s *MembershipService) MembershipStatus(ctx context.Context, space uuid.UUID, roles []string) (string, error) {
	open, err := s.openRequests(ctx)
	if err != nil {
		return "", err
	}
	return open.Standing(space, roles), nil
}

func (open *ViewerOpenRequests) Standing(space uuid.UUID, roles []string) string {
	switch {
	case slices.Contains(roles, cmp.Or(open.EntryRoles[space], open.EntryRole)):
		return "MEMBER"
	case open.Kinds[space] == "membership_invitation":
		return "INVITED"
	case open.Kinds[space] == "membership_application":
		return "APPLIED"
	default:
		return "NONE"
	}
}

// OpenRequest is the viewer's own open request on the space with its view. A page that read the viewer's standing on the
// space names the request, or that there is none: the views of the requests every face of that page carries (siblings) are
// loaded together once, for every face and every resolver that asks. Otherwise the view comes from the operation's one view
// batch.
func (s *MembershipService) OpenRequest(ctx context.Context, space uuid.UUID, page *PageMembership, siblings []uuid.UUID) (*RequestViews, uuid.UUID, error) {
	if page != nil {
		views, err := s.carriedViews(ctx, append(slices.Clone(siblings), page.RequestID))
		return views, page.RequestID, err
	}
	open, err := s.openRequests(ctx)
	if err != nil {
		return nil, uuid.Nil, err
	}
	memo := operationMemo(ctx)
	memo.mu.Lock()
	defer memo.mu.Unlock()
	if memo.view == nil {
		ids := make([]uuid.UUID, 0, len(open.IDs))
		for _, id := range open.IDs {
			ids = append(ids, id)
		}
		view, err := s.RequestViews(ctx, ids, true)
		if err != nil {
			return nil, uuid.Nil, err
		}
		memo.view = view
	}
	return memo.view, open.IDs[space], nil
}

// carriedViews are the views of the requests that faces of a page carry, each loaded once per operation with every other not
// yet loaded: a page of many faces reads them in one batch, and a request the viewer may not read has no view.
func (s *MembershipService) carriedViews(ctx context.Context, ids []uuid.UUID) (*RequestViews, error) {
	memo := operationMemo(ctx)
	memo.mu.Lock()
	defer memo.mu.Unlock()
	if memo.carried == nil {
		memo.carried = map[uuid.UUID]*RequestView{}
	}
	var missing []uuid.UUID
	for _, id := range ids {
		if _, loaded := memo.carried[id]; id != uuid.Nil && !loaded && !slices.Contains(missing, id) {
			missing = append(missing, id)
		}
	}
	if len(missing) != 0 {
		views, err := s.RequestViews(ctx, missing, true)
		if err != nil {
			return nil, err
		}
		for _, id := range missing {
			memo.carried[id] = views.Requests[id]
		}
	}
	result := &RequestViews{Requests: map[uuid.UUID]*RequestView{}}
	for _, id := range ids {
		if view := memo.carried[id]; view != nil {
			result.Requests[id] = view
		}
	}
	return result, nil
}

func (s *MembershipService) openRequests(ctx context.Context) (*ViewerOpenRequests, error) {
	return viewerOpenRequests(ctx, s.Repository)
}

// viewerOpenRequests is the operation's one read of the viewer's open requests, kept in its memo for every space that asks.
func viewerOpenRequests(ctx context.Context, reader interface {
	ViewerOpenRequests(context.Context, uuid.UUID) (*ViewerOpenRequests, error)
}) (*ViewerOpenRequests, error) {
	if ActorFrom(ctx).Anonymous {
		return &ViewerOpenRequests{}, nil
	}
	memo := operationMemo(ctx)
	memo.mu.Lock()
	defer memo.mu.Unlock()
	if memo.requests == nil {
		requests, err := reader.ViewerOpenRequests(ctx, VerdictActor(ctx))
		if err != nil {
			return nil, err
		}
		memo.requests = requests
	}
	return memo.requests, nil
}
