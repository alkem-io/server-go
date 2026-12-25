package kratos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/identity"
)

// ChangeEmail uses read-compare-write because Kratos v26.2.0 rejects JSON Patch test.
// The caller's identity lock serializes core commands, not out-of-band provider writes.
func (c *Client) ChangeEmail(ctx context.Context, id uuid.UUID, expected, email string) (*identity.Identity, error) {
	current, err := c.Identity(ctx, id)
	if err != nil {
		return nil, err
	}
	if current.Email == email && current.EmailVerified {
		return current, nil
	}
	// An address the provider already holds unverified, left so by an earlier attempt, is written again with its verification.
	if current.Email != expected && current.Email != email {
		return nil, domain.ErrConflict
	}
	// One provider write sets the address and its verification: an address that is written first and verified after
	// would be seen unverified in between, and its later verification would run the domain rule again.
	body, err := json.Marshal([]map[string]any{
		{"op": "replace", "path": "/traits/email", "value": email},
		{"op": "replace", "path": "/verifiable_addresses", "value": []map[string]any{{"value": email, "via": "email", "verified": true,
			"status": "completed", "verified_at": time.Now().UTC().Format(time.RFC3339Nano)}}},
	})
	if err != nil {
		return nil, fmt.Errorf("kratos email patch: %w", err)
	}
	raw, _, err := c.admin(ctx, http.MethodPatch, "/"+id.String(), body)
	if err != nil {
		return nil, err
	}
	var updated kratosIdentity
	if err := json.Unmarshal(raw, &updated); err != nil {
		return nil, fmt.Errorf("kratos email response: %w", err)
	}
	if updated.ID != id || updated.Traits.Email != email {
		return nil, fmt.Errorf("kratos email update not confirmed: %w", domain.ErrConflict)
	}
	if !updated.toIdentity(c.providers).EmailVerified {
		return nil, fmt.Errorf("kratos email update: %w: %w", identity.ErrEmailUnverified, domain.ErrConflict)
	}
	return updated.toIdentity(c.providers), nil
}

func (c *Client) InvalidateSessions(ctx context.Context, id uuid.UUID) error {
	_, _, err := c.admin(ctx, http.MethodDelete, "/"+id.String()+"/sessions", nil)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	return err
}
