package app

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/secretbox"
)

// MCPChoiceReader returns the bound requester's kind and the effective actor's selected choice for one tool.
type MCPChoiceReader interface {
	ReadMCPChoice(context.Context, []string) (requesterKind string, selected []string, err error)
}

type MCPBoardCandidate struct {
	ID, CreatedBy        uuid.UUID
	CreatedAt, UpdatedAt time.Time
}

type MCPContributionCandidate struct {
	ID, CalloutID, CreatedBy uuid.UUID
	CreatedAt, UpdatedAt     time.Time
	Kind                     string
	HasComments              bool
}

type MCPContributionQuery struct {
	Callout, Space *uuid.UUID
	Kinds          []string
	After          *MCPContributionCandidate
}

type MCPCommunity struct {
	ID   uuid.UUID
	Role string
}

type MCPCommunityActivity struct {
	RootID, ID, ActorID, SubjectID uuid.UUID
	RowID                          int64
	Type                           string
	CreatedAt                      time.Time
	Message                        *NativeMessageRef
}

// MCPActivityWindow is one community's page of events and whether an event the caller may read follows it.
type MCPActivityWindow struct {
	Rows    []MCPCommunityActivity
	HasNext bool
}

type MCPCommunityActivityQuery struct {
	Roots        []uuid.UUID
	After        []MCPCommunityActivity
	Scopes       []MCPActivityScope
	Types        []string
	Since        time.Time
	PerRoot      int32
	WithExcerpts bool
}

type MCPActivityScope struct{ RootID, ScopeID uuid.UUID }

type MCPTemplateCandidate struct {
	PackID, NodeID uuid.UUID
	Kind           string
}

type MCPResourceService struct {
	CursorKey    secretbox.Key
	PublicOrigin string
	Boot         *BootService
	Search       *SearchService
	Posts        *PostService
	Viewer       *ViewerService
	Audit        *AuditReadService
	WriteAudit   audit.Repository
	Comments     *NativeCommentsService
	Boards       interface {
		ReadMCPBoardMetadata(context.Context, uuid.UUID) (createdBy uuid.UUID, previewSettings json.RawMessage, err error)
		ListMCPWhiteboards(ctx context.Context, sortBy string, own bool, after *uuid.UUID, first int) (page []MCPBoardCandidate, hasNext bool, err error)
	}
	Contributions interface {
		ListMCPContributions(ctx context.Context, query MCPContributionQuery, first int) (page []MCPContributionCandidate, hasNext bool, err error)
	}
	Communities interface {
		// ListMCPCommunityScopes reads the caller's communities (only those named, when any are) with their readable
		// activity scopes in one statement.
		ListMCPCommunityScopes(ctx context.Context, communities []uuid.UUID) ([]MCPCommunity, []MCPActivityScope, error)
		ListMCPCommunityActivity(context.Context, MCPCommunityActivityQuery) (map[uuid.UUID]MCPActivityWindow, error)
	}
	Templates interface {
		ListMCPTemplates(ctx context.Context, pack *uuid.UUID, kinds, match []string, first int) ([]MCPTemplateCandidate, error)
		ReadMCPTemplateSection(context.Context, uuid.UUID) (json.RawMessage, error)
	}
	Scenes interface {
		ReadWhiteboardScene(context.Context, uuid.UUID) (WhiteboardScene, error)
	}
	ActivityKinds []string
}

type WhiteboardScene struct {
	Elements []json.RawMessage          `json:"elements"`
	Files    map[string]json.RawMessage `json:"files"`
}
