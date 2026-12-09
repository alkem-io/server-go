package entity

import "encoding/json"

// Section is one metadata content block attached to an entity (data-model §7):
// a named, typed-on-read JSONB blob, sibling to the profile, keyed by entity id.
// The generic store is never surfaced in the API — typed accessors (e.g.
// space.about) assemble from sections (Standard 7 / domain ≠ DB).
type Section struct {
	Name    string
	Content json.RawMessage
}
