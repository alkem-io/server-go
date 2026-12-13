package actors

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

//go:embed users.sql
var usersSQL string

type User struct {
	ID, AccountID               uuid.UUID
	CreatedAt                   time.Time
	FirstName, LastName, Email  string
	LegacyHandle                string
	Phone                       *string
	AuthenticationID            *uuid.UUID
	Settings                    json.RawMessage
	Contact, EmailContact       *bool
	Capabilities                []string
	DesignVersion               bool `json:"-"` // the stored design version is dropped, counted
	AccountCreatedAt            time.Time
	ServiceProfile              bool
	Notification                json.RawMessage
	SourceProfileID             uuid.UUID  `json:"-"`
	AccountProfileID            *uuid.UUID `json:"-"`
	UpdatedAt, AccountUpdatedAt time.Time
	RoleCredentials             int64 `json:"-"`
}

// ReadUsers prepares admitted identities without creating target graphs or bindings.
func ReadUsers(ctx context.Context, source pgx.Tx) ([]User, error) {
	rows, err := source.Query(ctx, usersSQL)
	if err != nil {
		return nil, fmt.Errorf("actor users: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[User])
}
