package kind

// RoomActivitySource is a fact's native send producer declaration. The first
// three fields bound the keyed structural read. The remaining fields interpret
// that observation in the writer, before the fact and message commit together.
type RoomActivitySource struct {
	Kind        string `json:"-"`
	RoomKind    string `json:"room_kind"`
	OwnerType   string `json:"owner_type"`
	ParentType  string `json:"parent_type"`
	PostState   string `json:"post_state,omitempty"`
	ExcludeKind string `json:"exclude_post_kind,omitempty"`
	RoomSubject bool   `json:"room_subject,omitempty"`
}

func (s RoomActivitySource) MatchesPost(kind, state string) bool {
	return (s.PostState == "" || s.PostState == state) && (s.ExcludeKind == "" || s.ExcludeKind != kind)
}
