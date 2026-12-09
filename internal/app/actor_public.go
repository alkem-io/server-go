package app

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type PublicActor struct {
	Organizations  []ActorOrganization `json:"organizations"`
	Memberships    []ActorMembership   `json:"memberships"`
	AssociateCount *int                `json:"associateCount"`
	Associates     []uuid.UUID         `json:"associates"`
	Admins         []uuid.UUID         `json:"admins"`
	Owners         []uuid.UUID         `json:"owners"`
	SpacesLed      []uuid.UUID         `json:"spacesLed"`
	SpacesMemberOf []uuid.UUID         `json:"spacesMemberOf"`
	Hosted         *ViewerHosted       `json:"hosted"`
	Account        *ViewerAccount      `json:"account"`
	Agent          *PublicAgent        `json:"agent"`
	References     []uuid.UUID         `json:"references"`
	Values         map[string][]string `json:"values"` // the detail fields the caller may read
}

type ActorOrganization struct {
	Organization uuid.UUID `json:"organization"`
	Roles        []string  `json:"roles"`
}

type ActorMembership struct {
	Space    uuid.UUID  `json:"space"`
	Roles    []string   `json:"roles"`
	JoinedAt *time.Time `json:"joinedAt"`
}

type PublicAgent struct {
	Kind                 *string         `json:"kind"`
	Engine               json.RawMessage `json:"engine"`
	KnowledgeKind        *string         `json:"knowledgeKind"`
	KnowledgeDescription *string         `json:"knowledgeDescription"`
	Knowledge            *uuid.UUID      `json:"knowledge"`
	ModelCard            json.RawMessage `json:"modelCard"`
}
