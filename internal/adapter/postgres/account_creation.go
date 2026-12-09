package postgres

import "encoding/json"

type accountCreationEntitlement struct {
	Name      string  `json:"name"`
	Allowed   bool    `json:"allowed"`
	Reason    *string `json:"reason"`
	Remaining *int32  `json:"remaining"`
}

type accountCreationKind struct {
	Kind          string                       `json:"kind"`
	Allowed       bool                         `json:"allowed"`
	Reason        *string                      `json:"reason"`
	ByEntitlement []accountCreationEntitlement `json:"byEntitlement"`
}

type accountCreation []accountCreationKind

// Both account readers supply rows ordered by kind and entitlement name.
func (choices *accountCreation) add(kind, name string, permitted, available bool, remaining *int32) {
	if len(*choices) == 0 || (*choices)[len(*choices)-1].Kind != kind {
		*choices = append(*choices, accountCreationKind{Kind: kind})
	}
	group := &(*choices)[len(*choices)-1]
	entry := accountCreationEntitlement{Name: name, Allowed: permitted && available, Remaining: remaining}
	switch {
	case !permitted:
		reason := "PRIVILEGE"
		entry.Reason, group.Reason = &reason, &reason
	case !available:
		reason := "ENTITLEMENT"
		entry.Reason = &reason
	}
	group.ByEntitlement = append(group.ByEntitlement, entry)
	group.Allowed = group.Allowed || entry.Allowed
}

func (choices accountCreation) document() (json.RawMessage, error) {
	if len(choices) == 0 {
		return json.RawMessage("[]"), nil
	}
	for i := range choices {
		if !choices[i].Allowed && choices[i].Reason == nil {
			reason := "ENTITLEMENT"
			choices[i].Reason = &reason
		}
	}
	return json.Marshal(choices)
}
