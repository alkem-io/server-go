package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

const APIKeyPrefix = "mcp_"
const APIKeyScopeRead = "read"
const APIKeyScopeTools = "tools"

type APIKey struct {
	ID, Actor                    uuid.UUID
	Name                         string
	Description                  *string
	Scopes                       []string
	CreatedAt                    time.Time
	ExpiresAt, RevokedAt, UsedAt *time.Time
	UsedFrom                     *netip.Addr
}

type APIKeyInput struct {
	Actor       uuid.UUID
	Name        string
	Description *string
	Scopes      []string
	ExpiresAt   *time.Time
}

type APIKeyTx interface {
	Credentials() credential.Repository
	Audit() audit.Repository
	APIKeyCapacity(context.Context, uuid.UUID) (int64, int64, error)
	InsertAPIKey(context.Context, APIKeyInput, [32]byte) (APIKey, error)
	APIKey(context.Context, uuid.UUID) (APIKey, error)
	RevokeAPIKey(context.Context, uuid.UUID, uuid.UUID) (APIKey, error)
	MarkAPIKeyUsed(context.Context, uuid.UUID, *netip.Addr) error
}

type LiveAPIKey struct {
	ID, Actor uuid.UUID
	Scopes    []string
}

type APIKeyService struct {
	List    func(context.Context, uuid.UUID) ([]APIKey, error)
	Lookup  func(context.Context, [32]byte) (LiveAPIKey, error)
	Write   func(context.Context, func(context.Context, APIKeyTx) error) error
	Resolve *ActorResolver
}

func (s *APIKeyService) Mint(ctx context.Context, input APIKeyInput) (APIKey, string, error) {
	actor := ActorFrom(ctx)
	if actor.Anonymous || actor.Requester == uuid.Nil {
		return APIKey{}, "", domain.ErrForbidden
	}
	if err := input.normalize(); err != nil {
		return APIKey{}, "", err
	}
	var secret [32]byte
	_, _ = rand.Read(secret[:]) // Go's system CSPRNG never returns an error on the supported runtime.
	plaintext := APIKeyPrefix + base64.RawURLEncoding.EncodeToString(secret[:])
	hash := sha256.Sum256([]byte(plaintext))
	var key APIKey
	err := s.Write(ctx, func(ctx context.Context, tx APIKeyTx) error {
		if actor.Requester != input.Actor {
			allowed, err := tx.Credentials().HasPrivilege(ctx, actor.Requester, input.Actor, credential.PrivilegeActorAPIKeyMint())
			if err != nil {
				return err
			}
			if !allowed {
				return domain.ErrForbidden
			}
		}
		limit, count, err := tx.APIKeyCapacity(ctx, input.Actor)
		if err != nil {
			return err
		}
		if count >= limit {
			return domain.ErrConflict
		}
		key, err = tx.InsertAPIKey(ctx, input, hash)
		if err != nil {
			return err
		}
		return appendAPIKeyAudit(ctx, tx, key, "minted")
	})
	if err != nil {
		return APIKey{}, "", err
	}
	return key, plaintext, nil
}

func (input *APIKeyInput) normalize() error {
	input.Name = strings.TrimSpace(input.Name)
	if input.Actor == uuid.Nil || input.Name == "" || utf8.RuneCountInString(input.Name) > 128 || len(input.Scopes) == 0 ||
		input.ExpiresAt != nil && !input.ExpiresAt.After(time.Now()) {
		return domain.ErrInvalid
	}
	var scopes []string
	for _, scope := range input.Scopes {
		if scope != APIKeyScopeRead && scope != APIKeyScopeTools {
			return domain.ErrInvalid
		}
		if !slices.Contains(scopes, scope) {
			scopes = append(scopes, scope)
		}
	}
	input.Scopes = scopes
	return nil
}

func (s *APIKeyService) Revoke(ctx context.Context, id uuid.UUID) (APIKey, error) {
	actor := ActorFrom(ctx)
	if actor.Anonymous || actor.Requester == uuid.Nil {
		return APIKey{}, domain.ErrNotFound
	}
	var key APIKey
	err := s.Write(ctx, func(ctx context.Context, tx APIKeyTx) error {
		var err error
		key, err = tx.APIKey(ctx, id)
		if err != nil {
			return err
		}
		if actor.Requester != key.Actor {
			allowed, err := tx.Credentials().HasPrivilege(ctx, actor.Requester, key.Actor, credential.PrivilegePlatformUsersAdmin())
			if err != nil {
				return err
			}
			if !allowed {
				return domain.ErrNotFound
			}
		}
		if key.RevokedAt != nil {
			return nil
		}
		key, err = tx.RevokeAPIKey(ctx, id, actor.Requester)
		if errors.Is(err, domain.ErrNotFound) { // A concurrent revoke already recorded its audit.
			key, err = tx.APIKey(ctx, id)
			return err
		}
		if err != nil {
			return err
		}
		return appendAPIKeyAudit(ctx, tx, key, "revoked")
	})
	return key, err
}

func appendAPIKeyAudit(ctx context.Context, tx APIKeyTx, key APIKey, action string) error {
	role := audit.InitiatorSelf
	if VerdictActor(ctx) != key.Actor {
		role = audit.InitiatorPlatformAdmin
	}
	payload, _ := json.Marshal(struct {
		Key uuid.UUID `json:"key_id"`
	}{Key: key.ID})
	return tx.Audit().Append(ctx, &audit.Write{Category: "mcp_api_key", Action: action, SubjectID: &key.Actor,
		InitiatorRole: role, Outcome: audit.OutcomeCompleted, Payload: payload})
}

// Admit is scoped to the MCP route. A live key needs an active actor and records only admitted use.
func (s *APIKeyService) Admit(ctx context.Context, plaintext string) (ActorContext, []string, error) {
	if plaintext == "" {
		return ActorContext{}, nil, ErrUnauthenticated
	}
	key, err := s.Lookup(WithActor(ctx, ActorContext{Anonymous: true}), sha256.Sum256([]byte(plaintext)))
	if err != nil {
		return ActorContext{}, nil, err
	}
	actor, err := s.Resolve.Resolve(ctx, key.Actor, uuid.Nil)
	if err != nil {
		return ActorContext{}, nil, err
	}
	actor.Authentication = SessionInfo{Authenticated: true, AuthMethods: []string{"mcp_api_key"}}
	err = s.Write(WithActor(ctx, actor), func(ctx context.Context, tx APIKeyTx) error {
		var ip *netip.Addr
		if client := ClientIPFrom(ctx); client.IsValid() {
			ip = &client
		}
		return tx.MarkAPIKeyUsed(ctx, key.ID, ip)
	})
	return actor, key.Scopes, err
}
