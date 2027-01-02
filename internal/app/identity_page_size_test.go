package app

import (
	"context"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/identity"
)

// keysetIdentities is a provider listing read by position tokens, pages of the asked size (250 at most, 250 for 0), as
// Kratos pages its identities; it records the rows each read returns.
type keysetIdentities struct {
	rows []identity.ProviderIdentity
	read []int
}

func (p *keysetIdentities) ListIdentities(_ context.Context, token string, size int) ([]identity.ProviderIdentity, string, error) {
	start := 0
	if token != "" {
		start, _ = strconv.Atoi(token)
	}
	if size <= 0 || size > 250 {
		size = 250
	}
	end, next := min(start+size, len(p.rows)), ""
	if end < len(p.rows) {
		next = strconv.Itoa(end)
	}
	p.read = append(p.read, end-start)
	return p.rows[start:end], next, nil
}

// identities(first: N) without a verification filter reads N+1 identities of 600 from the provider, not a page of 250;
// a request above the page maximum gets 500 and a next page, and paging to the end returns every identity once
// (alkem-io/server-go#237).
func TestIdentitiesReadOnlyTheirPageFromTheProvider(t *testing.T) {
	provider := &keysetIdentities{}
	for range 600 {
		provider.rows = append(provider.rows, identity.ProviderIdentity{ID: uuid.New(), VerificationStatus: "completed", IsVerified: true})
	}
	service := &IdentityReadService{Access: allowAll{}, Provider: provider}
	ctx := WithActor(t.Context(), ActorContext{Requester: uuid.New(), Effective: uuid.New()})
	for _, tc := range []struct {
		first, served int
		read          []int
	}{{50, 50, []int{51}}, {1000, 500, []int{250, 250, 1}}} {
		provider.read = nil
		page, err := service.Identities(ctx, "", tc.first, nil)
		require.NoError(t, err)
		require.Len(t, page.Edges, tc.served, "first=%d", tc.first)
		require.True(t, page.HasNext)
		require.Equal(t, tc.read, provider.read, "first=%d reads its page and the lookahead", tc.first)
	}
	provider.read = nil
	_, err := service.Identities(ctx, "VERIFIED", 50, nil)
	require.NoError(t, err)
	require.Equal(t, []int{250}, provider.read, "a verification filter reads whole provider pages")
	seen := map[uuid.UUID]bool{}
	var after *string
	for pages := 0; ; pages++ {
		require.Less(t, pages, 3, "paging by the page maximum ends")
		page, err := service.Identities(ctx, "", 500, after)
		require.NoError(t, err)
		for _, edge := range page.Edges {
			require.False(t, seen[edge.Identity.ID], "an identity is served once")
			seen[edge.Identity.ID] = true
		}
		if !page.HasNext {
			break
		}
		after = page.EndCursor
	}
	require.Len(t, seen, 600)
}
