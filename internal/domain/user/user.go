// Package user is the human actor. Identity comes from Kratos (003); the
// profile is the shared satellite; the account is a spine child.
package user

import "github.com/google/uuid"

type User struct {
	ID               uuid.UUID // = entity id
	Email            string
	FirstName        string
	LastName         string
	Phone            *string
	Language         *string
	Status           string
	KratosIdentityID *uuid.UUID
}
