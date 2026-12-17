package domain

import "github.com/google/uuid"

type AccessScope struct {
	Kind string    `json:"scope"`
	ID   uuid.UUID `json:"id"`
}

func (s AccessScope) Valid() bool {
	return s.ID != uuid.Nil && (s.Kind == "actor" || s.Kind == "subtree")
}

func (s AccessScope) MatchesActor(actor uuid.UUID) bool {
	return s.Kind != "actor" || actor == s.ID
}

type LiveAccessPair struct {
	Document uuid.UUID `json:"document"`
	Actor    uuid.UUID `json:"actor"`
}

type LiveAccessRequest struct {
	Scope AccessScope      `json:"scope"`
	Pairs []LiveAccessPair `json:"pairs"` // For actor scope, every pair belongs to that actor.
}

type LiveAccessLevel string

const (
	AccessNone      LiveAccessLevel = "none"
	AccessRead      LiveAccessLevel = "read"
	AccessEdit      LiveAccessLevel = "edit"
	AccessUnchanged LiveAccessLevel = "unchanged"
)

type LiveAccessVerdict struct {
	LiveAccessPair
	Level LiveAccessLevel `json:"level"`
}

func (l LiveAccessLevel) Loses(write bool) bool {
	return l != AccessUnchanged && l != AccessEdit && (l != AccessRead || write)
}
