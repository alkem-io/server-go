package app

import (
	"encoding/json"

	"github.com/google/uuid"
)

type CopyMode string

const (
	CopyModeCreate CopyMode = "create"
	CopyModeCopy   CopyMode = "copy"
)

type CopyNodeMode string

const (
	CopyNodeNew   CopyNodeMode = "new"
	CopyNodeAdopt CopyNodeMode = "adopt"
)

type AuthorizationEntityType string

type AuthorizationEntityKind string

type CopyPlanNode struct {
	Key        string
	ID         uuid.UUID
	Mode       CopyNodeMode
	EntityType AuthorizationEntityType
	Kind       AuthorizationEntityKind
	Parent     uuid.UUID
	Bucket     uuid.UUID
}

type CopyPlanChoiceSet struct {
	Key           string
	ID            uuid.UUID
	Owner         uuid.UUID
	AttributeType uuid.UUID
}

type CopyPlanChoice struct {
	Key       string
	ID        uuid.UUID
	ChoiceSet uuid.UUID
}

type CopyPlanLabel struct {
	Position  int32
	Owner     uuid.UUID
	ChoiceSet uuid.UUID
	Value     uuid.UUID
}

type CopyPlanFile struct {
	Bucket     uuid.UUID
	Digest     []byte
	SourceFile uuid.UUID
	FileID     uuid.UUID
}

// CopyPlan is ordinary server-requested data retained across the existing
// transaction retry. Every attempt rederives dependencies and authorization.
type CopyPlan struct {
	Parent            uuid.UUID
	Account           *uuid.UUID
	Mode              CopyMode
	Operation         AuthorizationPrivilege
	OperationResource uuid.UUID
	Requester         uuid.UUID
	Effective         uuid.UUID
	Blueprint         json.RawMessage
	Nodes             []CopyPlanNode
	ChoiceSets        []CopyPlanChoiceSet
	Choices           []CopyPlanChoice
	Labels            []CopyPlanLabel
	Files             []CopyPlanFile
	templateWire      bool
	staged            map[string]*preparedPostDocumentCopy
}
