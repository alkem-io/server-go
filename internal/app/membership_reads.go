package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type MembershipReadRepository interface {
	MembershipMembers(context.Context, MembershipListInput) (*MembershipList, error)
	MembershipRolePolicies(context.Context, uuid.UUID) ([]MembershipPolicy, error)
	MembershipRequestRecords(context.Context, []uuid.UUID) ([]*MembershipRequestRecord, error)
	MembershipRequestTransitions(context.Context, []string) (map[string][]RequestTransition, error)
	MembershipResourceRead(context.Context, uuid.UUID) (MembershipResource, error)
	MembershipRequestsPage(context.Context, RequestPageInput) (admitted bool, total int, page []uuid.UUID, err error)
	PlatformFieldReader
	ReadScope
	// MembershipJoinPreview also reports whether the self-join's ancestor check refuses the space of the face.
	MembershipJoinPreview(context.Context, *NodeHeader, uuid.UUID) ([]MembershipJoinStep, bool, error)
	ViewerPendingRequests(context.Context, uuid.UUID, *string) ([]*MembershipRequestRecord, error)
	MembershipRequestDecisions(context.Context, []AuthorizationDemand) ([]AuthorizationDecision, error)
	MembershipJoiningSpaces(context.Context, []uuid.UUID) (map[uuid.UUID][]JoiningSpace, error)
	InviteCandidates(context.Context, MembershipResource, string, MembershipListInput, int32) (*InviteCandidateChunk, error)
	ViewerOpenRequests(context.Context, uuid.UUID) (*ViewerOpenRequests, error)
}

type MembershipListInput struct {
	Entry     string
	Resource  uuid.UUID
	Role      *string
	ActorType *string
	Terms     *string
	State     *string
	First     int32
	AfterName *string
	AfterAt   *time.Time
	AfterID   *uuid.UUID
	// AfterUnpromoted is the cursor row's group in the promoted-first candidate lists
	AfterUnpromoted *bool
	Selection       SpaceSelection // the listed actors' face selection
	Total           bool           // members' totalCount is selected: the roster statement also counts every holder
}

type MembershipMember struct {
	ActorID     uuid.UUID  `json:"actor_id"`
	DisplayName string     `json:"display_name"`
	Roles       []string   `json:"roles"`
	JoinedAt    *time.Time `json:"joined_at"`
	Unpromoted  bool       `json:"-"`
}

type MembershipPolicy struct {
	Role       string   `json:"role"`
	ActorType  string   `json:"actor_type"`
	EntryModes []string `json:"entry_modes"`
	MinHolders *int     `json:"min_holders"`
	MaxHolders *int     `json:"max_holders"`
	Holders    int      `json:"holders"`
}

type MembershipList struct {
	Members     []MembershipMember
	Total       *int
	HasNext     bool
	HasPrevious bool
	Headers     map[uuid.UUID]*NodeHeader
}

type membershipCursor struct {
	Unpromoted bool      `json:"unpromoted,omitempty"`
	Name       string    `json:"name,omitempty"`
	At         time.Time `json:"at,omitempty"`
	ID         uuid.UUID `json:"id"`
}

func MembershipMemberCursor(member MembershipMember) string {
	return encodeJSONCursor(membershipCursor{Unpromoted: member.Unpromoted, Name: member.DisplayName, ID: member.ActorID})
}

func membershipListCursor(in MembershipListInput, first *int, maxFirst int, after *string) (MembershipListInput, error) {
	limit, err := clampPage(first, maxFirst)
	if err != nil {
		return in, err
	}
	in.First = limit
	if after == nil {
		return in, nil
	}
	cursor, err := decodeKeysetCursor(*after)
	in.AfterID, in.AfterName, in.AfterAt, in.AfterUnpromoted = &cursor.ID, &cursor.Name, &cursor.At, &cursor.Unpromoted
	return in, err
}

func decodeKeysetCursor(after string) (membershipCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(after)
	var cursor membershipCursor
	if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.ID == uuid.Nil {
		return cursor, domain.ErrInvalid
	}
	return cursor, nil
}

func (s *MembershipService) Members(ctx context.Context, input MembershipListInput, first int, after *string, selection SpaceSelection) (*MembershipList, error) {
	input, err := membershipListCursor(input, &first, membersPageLimit, after)
	if err != nil {
		return nil, err
	}
	var page *MembershipList
	err = s.Reader.WithReadScope(ctx, func(ctx context.Context) error { // one bound session for the roster and its faces
		if page, err = s.Repository.MembershipMembers(ctx, input); err == nil {
			page, err = s.completeMembershipActors(ctx, page, first, after != nil, selection)
		}
		return err
	})
	return page, err
}

// completeMembershipActors pages the members and reads their faces through the actor-face reader.
func (s *MembershipService) completeMembershipActors(ctx context.Context, page *MembershipList, first int, previous bool, selection SpaceSelection) (*MembershipList, error) {
	page.HasPrevious, page.HasNext = previous, len(page.Members) > first
	if page.HasNext {
		page.Members = page.Members[:first]
	}
	ids := make([]uuid.UUID, 0, len(page.Members))
	for _, member := range page.Members {
		ids = append(ids, member.ActorID)
	}
	if len(ids) == 0 {
		page.Headers = map[uuid.UUID]*NodeHeader{}
		return page, nil
	}
	var err error
	page.Headers, err = faceBatch(ctx, s.Repository, s.Reader, nil, ids, selection)
	return page, err
}

func (s *MembershipService) RolePolicies(ctx context.Context, resource uuid.UUID) ([]MembershipPolicy, error) {
	return s.Repository.MembershipRolePolicies(ctx, resource)
}
