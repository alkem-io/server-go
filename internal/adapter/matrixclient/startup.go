package matrixclient

import (
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// ValidateWriteRoutes checks the complete wiring once, before the routes are mounted.
func ValidateWriteRoutes(auth *Auth, send *SendHandler, state *StateHandler) error {
	return errors.Join(auth.Validate(), send.Validate(), state.Validate())
}

func (a *Auth) Validate() error {
	switch {
	case a == nil:
		return errors.New("matrix authentication is required")
	case a.Provider == nil:
		return errors.New("matrix authentication requires the identity provider")
	case a.Grants == nil:
		return errors.New("matrix authentication requires device grants")
	case a.Resolve == nil:
		return errors.New("matrix authentication requires the actor resolver")
	case a.Logger == nil:
		return errors.New("matrix authentication requires a logger")
	}
	return nil
}

func (h *SendHandler) Validate() error {
	switch {
	case h == nil:
		return errors.New("matrix send handler is required")
	case h.Messages == nil:
		return errors.New("matrix send requires the message writer")
	case h.Logger == nil:
		return errors.New("matrix send requires a logger")
	case h.IDs.Server == "":
		return errors.New("matrix send requires the address codec")
	case h.MaxRequestBytes <= 0:
		return errors.New("matrix send requires a positive request limit")
	}
	return nil
}

func (h *StateHandler) Validate() error {
	switch {
	case h == nil:
		return errors.New("matrix state handler is required")
	case h.Messages == nil:
		return errors.New("matrix state requires the message writer")
	case h.Logger == nil:
		return errors.New("matrix state requires a logger")
	case h.IDs.Server == "":
		return errors.New("matrix state requires the address codec")
	case h.MaxRequestBytes <= 0:
		return errors.New("matrix state requires a positive request limit")
	}
	for _, typ := range receiptTypes {
		if h.ReceiptKinds[typ] == uuid.Nil {
			return fmt.Errorf("matrix state requires the %s receipt binding", typ)
		}
	}
	return h.Typing.Validate()
}
