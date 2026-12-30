package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/identity"
)

type identityPosition struct {
	Token  string `json:"token"`
	Offset int    `json:"offset"`
}

type IdentityEdge struct {
	Identity identity.ProviderIdentity
	Cursor   string
}

type IdentityPage struct {
	Edges     []IdentityEdge
	HasNext   bool
	EndCursor *string
}

type IdentityReadService struct {
	Access interface {
		HasPrivilege(ctx context.Context, actor, target uuid.UUID, privilege string) (bool, error)
	}
	Provider interface {
		// ListIdentities reads the provider page at token: size identities, or the provider's whole page when size is 0.
		ListIdentities(ctx context.Context, token string, size int) ([]identity.ProviderIdentity, string, error)
	}
}

// Identities filters the provider's listing by verification under PLATFORM_USERS_ADMIN, reading provider pages from the
// cursor's position until first matches and a lookahead are found or the provider has no more; hasNextPage holds while a
// lookahead match remains.
func (s *IdentityReadService) Identities(ctx context.Context, verification string, first int, after *string) (*IdentityPage, error) {
	if _, err := clampPage(&first, identitiesPageLimit); err != nil {
		return nil, err
	}
	at := identityPosition{}
	if after != nil {
		raw, err := base64.RawURLEncoding.DecodeString(*after)
		if err != nil || json.Unmarshal(raw, &at) != nil || at.Offset < 0 {
			return nil, domain.ErrInvalid
		}
	}
	allowed, err := s.Access.HasPrivilege(ctx, VerdictActor(ctx), entity.PlatformID, "PLATFORM_USERS_ADMIN")
	switch {
	case err != nil:
		return nil, err
	case !allowed:
		return nil, domain.ErrForbidden
	}
	return s.scan(ctx, at, verification, first)
}

// scan reads provider pages from at and stops at the lookahead match; the public cursor is always the last edge served, never the
// lookahead. Otherwise the page ends at its last edge when the provider has no more (#237: no window of pages ends it short).
func (s *IdentityReadService) scan(ctx context.Context, at identityPosition, verification string, first int) (*IdentityPage, error) {
	page, next := &IdentityPage{Edges: []IdentityEdge{}}, &at
	for read := 0; next != nil; read++ {
		size := 0 // a verification filter reads whole provider pages; without one, every row read is an edge or the lookahead
		if verification == "" {
			size = next.Offset + first + 1 - len(page.Edges)
		}
		rows, token, err := s.Provider.ListIdentities(ctx, next.Token, size)
		switch {
		case err == nil:
		case read == 0 && next.Token != "" && errors.Is(err, domain.ErrInvalid): // the provider refused the caller's cursor
			return nil, fmt.Errorf("identity cursor: %w (%s)", domain.ErrInvalid, err.Error())
		default: // any other provider failure is the provider's: one public cause, the upstream detail kept as text
			return nil, fmt.Errorf("identity provider: %w (%s)", domain.ErrUnavailable, err.Error())
		}
		for i := next.Offset; i < len(rows); i++ {
			if !identityMatches(rows[i], verification) {
				continue
			}
			if len(page.Edges) == first { // the lookahead match proves a next page; the cursor is the last edge served
				page.HasNext, page.EndCursor = true, &page.Edges[first-1].Cursor
				return page, nil
			}
			page.Edges = append(page.Edges, IdentityEdge{Identity: rows[i], Cursor: encodeJSONCursor(identityPosition{Token: next.Token, Offset: i + 1})})
		}
		if next = nil; token != "" {
			next = &identityPosition{Token: token}
		}
	}
	if n := len(page.Edges); n > 0 {
		page.EndCursor = &page.Edges[n-1].Cursor
	}
	return page, nil
}

// identityMatches is legacy's filter on the first verifiable address: VERIFIED is a verified address, UNVERIFIED an address
// not yet verified (S:services/infrastructure/kratos/kratos.service.ts:550-573,612-635).
func identityMatches(p identity.ProviderIdentity, verification string) bool {
	switch verification {
	case "VERIFIED":
		return p.IsVerified
	case "UNVERIFIED":
		return !p.IsVerified && p.VerificationStatus != "unknown"
	}
	return true
}
