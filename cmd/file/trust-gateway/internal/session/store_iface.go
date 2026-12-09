package session

import "time"

// Store is the session store the flow engine and the HTTP service call: Memory's methods they use, so a store
// held in the deployment's database can stand in for the in-process one.
type Store interface {
	New(correlationID, oauthState, clientState, conformance string, ttl time.Duration) *Session
	GetByState(oauthState string) (*Session, error)
	ViewByID(correlationID string) (View, error)
	ConsumeForResume(session *Session) ([]byte, error)
	Update(session *Session, mutate func())
	SetState(session *Session, oauthState string)
	Finalize(session *Session)
}
