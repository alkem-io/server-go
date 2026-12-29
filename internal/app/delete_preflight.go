package app

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// deleteBlockerSampleCap is legacy's ACCOUNT_DELETION_BLOCKER_LIST_CAP (S:domain/community/user/account-deletion/
// account.deletion.blocker.service.ts:9): the samples shown per group; the counts and the decision cover every member.
const deleteBlockerSampleCap int32 = 25

// DeleteBlockerGroup is one (kind, blocking target type) of a node's delete blockers.
type DeleteBlockerGroup struct {
	Kind, ResourceKind  string
	Total, Unresolvable int
	Samples             []DeleteBlockerSample
}

// DeleteBlockerSample is a sample with the caller's DELETE on it, read as an actor face or a page node.
type DeleteBlockerSample struct {
	ID               uuid.UUID
	Deletable, Actor bool
}

// DeletePreflight is the decision over every member, the groups and an actor's subscription link; Headers faces
// the samples and SessionFresh answers for the viewer (deletePreflight).
type DeletePreflight struct {
	Allowed            bool
	SubscriptionLinked *bool
	SessionFresh       *bool
	Blockers           []DeleteBlockerGroup
	Headers            BootDocument
}

// DeleteBlockerRows is READ on the node (masking), the delete's gate, whether an operation can remove the node in its
// current state (a membership request ends through its lifecycle's CANCEL, available only in some states), an actor's
// subscription link and the blocker groups.
type DeleteBlockerRows struct {
	Readable, Admitted, Operable bool
	SubscriptionLinked           *bool
	Groups                       []DeleteBlockerGroup
	Parent                       *uuid.UUID
	KnowledgeUsers               []uuid.UUID
}

type DeletePreflightRows interface {
	DeletePreflightRows(ctx context.Context, node uuid.UUID, sampleLimit int32) (DeleteBlockerRows, error)
}

type DeletePreflightService struct {
	Repo interface {
		PlatformFieldReader
		DeletePreflightRows
	}
	Reader SubtreeRepository
}

// DeleteBlockers is the one blocker decision over every member: deletePreflight answers with it and its
// samples, and every delete intent calls it again with its own transaction's rows and no samples before writing
// (deleteSpace among them).
func DeleteBlockers(ctx context.Context, rows DeletePreflightRows, node uuid.UUID, samples int32) (*DeletePreflight, error) {
	return checkedDeleteBlockers(rows.DeletePreflightRows(ctx, node, samples))
}

func checkedDeleteBlockers(read DeleteBlockerRows, err error) (*DeletePreflight, error) {
	switch {
	case err != nil:
		return nil, err
	case !read.Readable:
		return nil, domain.ErrNotFound
	case !read.Admitted:
		return nil, domain.ErrForbidden
	}
	result := &DeletePreflight{Allowed: read.Operable, SubscriptionLinked: read.SubscriptionLinked, Blockers: read.Groups, Headers: BootDocument{}}
	for _, g := range read.Groups { // a confirmed delete resolves each knowledge user its deleter may delete
		result.Allowed = result.Allowed && (g.Total == 0 || g.Kind == "KNOWLEDGE_USERS" && g.Unresolvable == 0)
	}
	return result, nil
}

// Preflight is deletePreflight: the blocker decision, and the samples faced by their URLs in one face batch.
func (s *DeletePreflightService) Preflight(ctx context.Context, node uuid.UUID, selection SpaceSelection) (*DeletePreflight, error) {
	var result *DeletePreflight
	err := s.Reader.WithReadScope(ctx, func(ctx context.Context) (err error) {
		if result, err = DeleteBlockers(ctx, s.Repo, node, deleteBlockerSampleCap); err != nil {
			return err
		}
		var ids, actors []uuid.UUID
		for _, g := range result.Blockers {
			for _, sample := range g.Samples {
				if sample.Actor {
					actors = append(actors, sample.ID)
				} else {
					ids = append(ids, sample.ID)
				}
			}
		}
		if len(ids)+len(actors) > 0 { // a sample is named by its URL, completed by its ancestors' headers
			selection.Fields, selection.ActorFields = append(slices.Clip(selection.Fields), "url"), append(slices.Clip(selection.ActorFields), "url")
			selection.Parents = true
			result.Headers, err = faceBatch(ctx, s.Repo, s.Reader, ids, actors, selection)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if actor := ActorFrom(ctx); actor.Effective == node {
		result.SessionFresh = &actor.Authentication.Fresh
	}
	return result, nil
}
