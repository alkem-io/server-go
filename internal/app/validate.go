package app

import (
	"errors"
	"fmt"
)

// ErrValidation maps application input failures to the transport validation code.
var ErrValidation = errors.New("validation")

// ValidationError separates Go-authored client guidance from its diagnostic cause.
type ValidationError struct {
	Code    string
	Message string
	Cause   error
}

func (e *ValidationError) Error() string        { return fmt.Sprintf("%s: %v", e.Message, e.Cause) }
func (e *ValidationError) Unwrap() error        { return e.Cause }
func (e *ValidationError) Is(target error) bool { return target == ErrValidation }
