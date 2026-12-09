// Package domain holds cross-aggregate domain primitives: sentinel errors
// shared by all repository interfaces. Aggregate packages live in
// subdirectories and may import this package (domain → domain only; never
// adapter, app, or infrastructure).
package domain

import "errors"

var (
	// ErrNotFound is returned by repositories when no row matches.
	ErrNotFound = errors.New("not found")
	// ErrConflict is returned on uniqueness violations (duplicate handle,
	// duplicate credential, second PENDING application, ...).
	ErrConflict = errors.New("conflict")
	// ErrInvalid is returned when a DB-level guard rejects an operation
	// (illegal hierarchy, disallowed role, wrong contribution type — the
	// AK* SQLSTATEs).
	ErrInvalid = errors.New("invalid")
	// ErrForbidden is an authorization denial on an entity the actor may
	// SEE (READ denials mask as ErrNotFound instead).
	ErrForbidden   = errors.New("forbidden")
	ErrEntitlement = errors.New("entitlement unavailable")
	// ErrKindUnbound is returned when code attempts to enqueue an outbox event
	// for a kind that has no registered capability binding (bindings:{} in
	// attribute_type, or kind not declared at all). Fail-closed: the event is
	// never written, not merely unconsumed.
	ErrKindUnbound = errors.New("kind unbound")
	// ErrUnavailable is returned when a bound on the work expired (the database transaction timeout or the
	// intent's deadline): nothing the work wrote was admitted and the request may be retried.
	ErrUnavailable = errors.New("unavailable")
)
