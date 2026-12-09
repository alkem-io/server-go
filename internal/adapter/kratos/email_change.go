package kratos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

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
	if current.Email == email {
		return current, nil
	}
	if current.Email != expected {
		return nil, domain.ErrConflict
	}
	body, err := json.Marshal([]map[string]any{{"op": "replace", "path": "/traits/email", "value": email}})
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
	if err := c.verifyChangedEmail(ctx, id, email, &updated); err != nil {
		c.Logger.Warn("identity email verification failed", zap.String("identityID", id.String()), zap.Error(err))
	}
	return updated.toIdentity(c.providers), nil
}

func (c *Client) verifyChangedEmail(ctx context.Context, id uuid.UUID, email string, updated *kratosIdentity) error {
	for index, address := range updated.VerifiableAddresses {
		if !strings.EqualFold(address.Value, email) {
			continue
		}
		base := fmt.Sprintf("/verifiable_addresses/%d/", index)
		patch, err := json.Marshal([]map[string]any{
			{"op": "add", "path": base + "verified", "value": true},
			{"op": "add", "path": base + "status", "value": "completed"},
			{"op": "add", "path": base + "verified_at", "value": time.Now().UTC().Format(time.RFC3339Nano)},
		})
		if err != nil {
			return fmt.Errorf("kratos email verification patch: %w", err)
		}
		if _, _, err := c.admin(ctx, http.MethodPatch, "/"+id.String(), patch); err != nil {
			return err
		}
		return nil
	}
	c.Logger.Warn("identity email has no verifiable address", zap.String("identityID", id.String()))
	return nil
}

func (c *Client) InvalidateSessions(ctx context.Context, id uuid.UUID) error {
	_, _, err := c.admin(ctx, http.MethodDelete, "/"+id.String()+"/sessions", nil)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	return err
}
