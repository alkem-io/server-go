package app

// AuthorizationReadField uses the canonical DB field enum at the adapter edge.
type AuthorizationReadField string

type AuthorizationReadPath struct {
	Path []AuthorizationReadField
}
