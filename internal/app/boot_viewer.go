package app

import (
	"encoding/json"

	"github.com/google/uuid"
)

type ViewerAccount struct {
	ID                 uuid.UUID             `json:"id"`
	HostID             *uuid.UUID            `json:"hostId"`
	CanAcceptTransfer  bool                  `json:"canAcceptTransfer"`
	SubscriptionLinked bool                  `json:"externalSubscriptionLinked"` // an assignment carries an external reference
	Entitlements       json.RawMessage       `json:"entitlements"`
	CanCreate          json.RawMessage       `json:"canCreate"`
	Hosted             ViewerHosted          `json:"hosted"`
	AssignmentsAllowed bool                  `json:"-"` // the request actor holds planAssignments' declared field privilege
	HostedUnread       bool                  `json:"-"` // its row was read without hosted (after the page): a selected hosted answers the marker
	Assignments        []SpacePlanAssignment `json:"-"` // AccountSummary.planAssignments when asked and allowed
}

type ViewerHosted struct {
	Spaces    []uuid.UUID `json:"spaces"`
	Agents    []uuid.UUID `json:"agents"`
	Packs     []uuid.UUID `json:"packs"`
	Homepages []uuid.UUID `json:"homepages"`
}
