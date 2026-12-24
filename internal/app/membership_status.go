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
}

// ViewerMemo holds one read scope's open requests and views for all its spaces.
type ViewerMemo struct {
	mu       sync.Mutex
	requests *ViewerOpenRequests
	view     *RequestViews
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
// space names the request, or that there is none, and only that request's view is loaded; otherwise the view comes from the
// operation's one view batch.
func (s *MembershipService) OpenRequest(ctx context.Context, space uuid.UUID, page *PageMembership) (*RequestViews, uuid.UUID, error) {
	if page != nil {
		views, err := s.RequestViews(ctx, slices.DeleteFunc([]uuid.UUID{page.RequestID}, func(id uuid.UUID) bool { return id == uuid.Nil }), true)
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
