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

// Identities filters the provider's listing by verification under PLATFORM_USERS_ADMIN, reading it from the cursor's
// position in the rounds of CollectPage until first matches and one more are found or the provider has no more.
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
	edges, hasNext, err := CollectPage(ctx, first, s.round(at, verification))
	if err != nil {
		return nil, err
	}
	page := &IdentityPage{Edges: edges, HasNext: hasNext}
	if n := len(edges); n > 0 {
		page.EndCursor = &edges[n-1].Cursor
	}
	return page, nil
}

// round reads at least span identities of the provider's listing from at, the scan position it keeps and moves past every
// identity it reads: provider pages are keyset pages, so a position is a page's token and the offset read within it, and a
// matching identity's cursor is the position just after it. Without a filter every identity is an edge, so a round reads
// exactly its span; with one it reads whole provider pages, one provider call each, and never reads a page twice.
func (s *IdentityReadService) round(at identityPosition, verification string) func(context.Context, int) (RoundRead[IdentityEdge], error) {
	calls := 0
	return func(ctx context.Context, span int) (RoundRead[IdentityEdge], error) {
		var read RoundRead[IdentityEdge]
		for read.Read < span {
			size := 0
			if verification == "" {
				size = at.Offset + span - read.Read
			}
			rows, token, err := s.Provider.ListIdentities(ctx, at.Token, size)
			switch {
			case err == nil:
			case calls == 0 && at.Token != "" && errors.Is(err, domain.ErrInvalid): // the provider refused the caller's cursor
				return read, fmt.Errorf("identity cursor: %w (%s)", domain.ErrInvalid, err.Error())
			default: // any other provider failure is the provider's: one public cause, the upstream detail kept as text
				return read, fmt.Errorf("identity provider: %w (%s)", domain.ErrUnavailable, err.Error())
			}
			calls++
			for ; at.Offset < len(rows); at.Offset++ {
				read.Read++
				if identityMatches(rows[at.Offset], verification) {
					read.Rows = append(read.Rows, IdentityEdge{Identity: rows[at.Offset],
						Cursor: encodeJSONCursor(identityPosition{Token: at.Token, Offset: at.Offset + 1})})
				}
			}
			if token == "" {
				read.Done = true
				break
			}
			at = identityPosition{Token: token}
		}
		return read, nil
	}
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
