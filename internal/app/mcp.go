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
	Readable             bool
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
	Sample         int32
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
		ListMCPWhiteboardCandidates(context.Context, string, bool, *uuid.UUID, int32) ([]MCPBoardCandidate, error)
	}
	Contributions interface {
		ListMCPContributionCandidates(context.Context, MCPContributionQuery) ([]MCPContributionCandidate, error)
	}
	Communities interface {
		// ListMCPCommunityScopes reads the caller's communities (only those named, when any are) with their readable
		// activity scopes in one statement.
		ListMCPCommunityScopes(ctx context.Context, communities []uuid.UUID) ([]MCPCommunity, []MCPActivityScope, error)
		ListMCPCommunityActivity(context.Context, MCPCommunityActivityQuery) ([]MCPCommunityActivity, error)
	}
	Templates interface {
		ListMCPTemplateCandidates(context.Context, *uuid.UUID, []string) ([]MCPTemplateCandidate, error)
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
