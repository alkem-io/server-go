package app

// RemovedReadPathError marks a caller of the removed read engine without a keyed read yet (a placeholder site); it
// unwraps to the site's designed refusal, so the wire answer is unchanged.
type RemovedReadPathError struct {
	Site    string
	Refusal error
}

func (e *RemovedReadPathError) Error() string { return "removed read path " + e.Site }

func (e *RemovedReadPathError) Unwrap() error { return e.Refusal }
