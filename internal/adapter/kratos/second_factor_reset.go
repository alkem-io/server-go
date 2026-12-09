package kratos

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/identity"
)

func (c *Client) DeleteSecondFactor(ctx context.Context, id uuid.UUID, factor identity.SecondFactorCredential) (bool, error) {
	_, err := c.resetAdmin(ctx, http.MethodDelete, "/"+id.String()+"/credentials/"+string(factor), nil)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (c *Client) RevokeResetSessions(ctx context.Context, id uuid.UUID) (int, error) {
	// Kratos v26.2.0 session/handler.go:619–647 reports the active total before pagination.
	_, headers, err := c.admin(ctx, http.MethodGet, "/"+id.String()+"/sessions?active=true&page_size=1", nil)
	if err != nil {
		return 0, err
	}
	total, err := strconv.ParseUint(headers.Get("X-Total-Count"), 10, 31) // nonnegative GraphQL Int
	if err != nil {
		return 0, domain.ErrUnavailable
	}
	if err := c.InvalidateSessions(ctx, id); err != nil {
		return 0, err
	}
	return int(total), nil
}

type resetPasswordIdentity struct {
	kratosIdentity
	SchemaID       json.RawMessage `json:"schema_id"`
	Traits         json.RawMessage `json:"traits"`
	MetadataPublic json.RawMessage `json:"metadata_public"`
	MetadataAdmin  json.RawMessage `json:"metadata_admin"`
	ExternalID     json.RawMessage `json:"external_id"`
}

func (c *Client) readResetPassword(ctx context.Context, id uuid.UUID) (*resetPasswordIdentity, error) {
	raw, err := c.resetAdmin(ctx, http.MethodGet, "/"+id.String()+"?include_credential=password", nil)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil
	}
	var snapshot resetPasswordIdentity
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil, err
	}
	if snapshot.ID != id {
		return nil, domain.ErrUnavailable
	}
	if snapshot.Credentials.Password == nil {
		return nil, nil
	}
	return &snapshot, nil
}

func (c *Client) ReplaceResetPassword(ctx context.Context, id uuid.UUID) (bool, *time.Time, error) {
	snapshot, err := c.readResetPassword(ctx, id)
	if snapshot == nil {
		return false, nil, err
	}
	var secret [32]byte
	_, _ = rand.Read(secret[:]) // Go's system CSPRNG always fills the buffer.
	// Kratos PUT replaces identity fields, so carry the current values through.
	body, _ := json.Marshal(map[string]any{ // the raw fields were decoded, all other values are strings
		"schema_id": snapshot.SchemaID, "state": snapshot.State, "traits": snapshot.Traits,
		"metadata_public": snapshot.MetadataPublic, "metadata_admin": snapshot.MetadataAdmin, "external_id": snapshot.ExternalID,
		"credentials": map[string]any{"password": map[string]any{"config": map[string]string{
			"password": base64.RawURLEncoding.EncodeToString(secret[:]),
		}}},
	})
	if _, err := c.resetAdmin(ctx, http.MethodPut, "/"+id.String(), body); err != nil {
		return false, nil, err
	}
	// The PUT response has a zero credential update time. Read the stored time.
	after, err := c.readResetPassword(ctx, id)
	if after == nil || after.Credentials.Password.UpdatedAt.IsZero() {
		return true, nil, err
	}
	return true, &after.Credentials.Password.UpdatedAt, nil
}

func (c *Client) resetAdmin(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw, _, err := c.admin(ctx, method, path, body)
	return raw, err
}
