package app

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

var ErrInvalidWOPIToken = errors.New("invalid WOPI token")

type WOPIClaims struct {
	Requester         uuid.UUID     `json:"requester"`
	Effective         uuid.UUID     `json:"effective"`
	Document          uuid.UUID     `json:"document"`
	Operation         FileOperation `json:"operation"`
	OperationResource uuid.UUID     `json:"operation_resource"`
	ExpiresAt         int64         `json:"exp"`
}

type WOPITokenSigner interface {
	SignWOPI(context.Context, WOPIClaims, time.Time) (string, error)
}
