package logging

import (
	"context"
	"strings"
	"syscall"

	"go.uber.org/zap"
)

// Diagnostic is an application-authored error message safe to log.
// Keep external errors and supplied values in the cause.
type Diagnostic string

func (d Diagnostic) Error() string { return string(d) }

func (d Diagnostic) Wrap(cause error) error {
	if cause == nil {
		return nil
	}
	return diagnosedError{cause: cause, detail: d, prefix: true}
}

// Annotate supplies diagnostic text while retaining the existing error and its chain.
func (d Diagnostic) Annotate(cause error) error {
	return diagnosedError{cause: cause, detail: d}
}

type diagnosedError struct {
	cause  error
	detail Diagnostic
	prefix bool
}

func (e diagnosedError) Error() string {
	if e.prefix {
		return string(e.detail) + ": " + e.cause.Error()
	}
	return e.cause.Error()
}

func (e diagnosedError) Unwrap() error { return e.cause }

// RecoveredPanic captures runtime frames while the panicking call stack is live.
func RecoveredPanic(detail Diagnostic) error {
	return panicDiagnostic{Diagnostic: detail, stack: zap.StackSkip("stack", 1).String}
}

type panicDiagnostic struct {
	Diagnostic
	stack string
}

func (e panicDiagnostic) Unwrap() error { return e.Diagnostic }

// ErrorDetails emits authored diagnostic text and recognized system causes.
func ErrorDetails(err error) zap.Field { return zap.Error(diagnosticError{err}) }

type diagnosticError struct{ cause error }

func (e diagnosticError) Error() string { return strings.Join(diagnosticParts(nil, e.cause), ": ") }

func diagnosticParts(parts []string, err error) []string {
	switch e := err.(type) { //nolint:errorlint // Visit each layer in order and expose only its authored text.
	case Diagnostic, InvalidSetting, syscall.Errno:
		return append(parts, e.Error())
	case diagnosedError:
		return diagnosticParts(append(parts, string(e.detail)), e.cause)
	case interface{ SQLState() string }:
		if code := e.SQLState(); sqlstate.MatchString(code) {
			return append(parts, "PostgreSQL SQLSTATE "+code)
		}
	case interface{ Unwrap() []error }:
		for _, cause := range e.Unwrap() {
			parts = diagnosticParts(parts, cause)
		}
	case interface{ Unwrap() error }:
		return diagnosticParts(parts, e.Unwrap())
	default:
		if err == context.Canceled || err == context.DeadlineExceeded { //nolint:errorlint // Only the standard sentinel texts can be emitted here.
			return append(parts, err.Error())
		}
	}
	return parts
}
