package app

import (
	"errors"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

var ErrDelegationUnsupported = errors.New("delegated file continuations are not supported")

type FileOperation string

const (
	FileOperationRead          FileOperation = "READ"
	FileOperationUpdateContent FileOperation = "UPDATE_CONTENT"
)

// ValidateContinuationIdentity checks the shape of the pair carried by a verified credential.
func ValidateContinuationIdentity(identity ActingIdentity) error {
	if identity.Requester == uuid.Nil || identity.Effective == uuid.Nil {
		return domain.ErrInvalid
	}
	return nil
}
