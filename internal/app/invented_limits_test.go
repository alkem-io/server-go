package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/kind"
)

// previewRepo records the event a notification preview reads its audience for.
type previewRepo struct {
	NotificationRepository
	event kind.OutboxEvent
}

func (p *previewRepo) NotificationPreview(_ context.Context, event kind.OutboxEvent, _, _ string, _ uuid.UUID, _ int) ([]NotificationPreviewRecipient, error) {
	p.event = event
	return nil, nil
}

// A preview names as many affected and mentioned actors as its event carries: the old 100 refused more (#237 A-O38).
func TestNotificationPreviewAnswersEveryNamedActor(t *testing.T) {
	ids := make([]any, 800)
	for i := range ids {
		ids[i] = uuid.NewString()
	}
	repo := &previewRepo{}
	service := &NotificationService{Repo: repo}
	_, err := service.Preview(t.Context(), "post.created.v1", "", uuid.New(),
		map[string]any{"mentioned_actor_ids": ids, "affected_actor_ids": ids}, nil, 20, nil)
	require.NoError(t, err)
	var payload struct {
		Mentioned []uuid.UUID `json:"mentioned_actor_ids"`
		Affected  []uuid.UUID `json:"affected_actor_ids"`
	}
	require.NoError(t, json.Unmarshal(repo.event.Payload, &payload))
	require.Len(t, payload.Mentioned, 800, "every mentioned actor reaches the audience read")
	require.Len(t, payload.Affected, 800)
}

// identityPages is a provider listing in fixed pages, counting the pages read.
type identityPages struct {
	pages [][]identity.ProviderIdentity
	reads int
}

func (p *identityPages) ListIdentities(_ context.Context, token string, _ int) ([]identity.ProviderIdentity, string, error) {
	p.reads++
	page := 0
	if token != "" {
		page = int(token[0] - '0')
	}
	next := ""
	if page+1 < len(p.pages) {
		next = string(rune('0' + page + 1))
	}
	return p.pages[page], next, nil
}

type allowAll struct{}

func (allowAll) HasPrivilege(context.Context, uuid.UUID, uuid.UUID, string) (bool, error) {
	return true, nil
}

// A filter matching 1 in 400 identities with first 3 returns its 3 rows in one request, however many provider pages lie
// between them: no window of pages ends the page short (#237 A-O40).
func TestIdentitiesReadUntilTheirPageIsFull(t *testing.T) {
	provider := &identityPages{}
	var matches []uuid.UUID
	for page := range 6 {
		rows := make([]identity.ProviderIdentity, 250)
		for i := range rows {
			rows[i] = identity.ProviderIdentity{ID: uuid.New(), VerificationStatus: "completed", IsVerified: true}
			if (page*250+i)%400 == 399 {
				rows[i].IsVerified, rows[i].VerificationStatus = false, "pending"
				matches = append(matches, rows[i].ID)
			}
		}
		provider.pages = append(provider.pages, rows)
	}
	require.Len(t, matches, 3)
	service := &IdentityReadService{Access: allowAll{}, Provider: provider}
	ctx := WithActor(t.Context(), ActorContext{Requester: uuid.New(), Effective: uuid.New()})
	page, err := service.Identities(ctx, "UNVERIFIED", 3, nil)
	require.NoError(t, err)
	got := make([]uuid.UUID, 0, len(page.Edges))
	for _, edge := range page.Edges {
		got = append(got, edge.Identity.ID)
	}
	require.Equal(t, matches, got, "all three in one request")
	require.False(t, page.HasNext, "the listing was read to its end for the lookahead")
	require.Equal(t, 6, provider.reads, "each provider page once")
	provider.reads = 0
	page, err = service.Identities(ctx, "UNVERIFIED", 1, nil)
	require.NoError(t, err)
	require.Len(t, page.Edges, 1, "the first match, on the second provider page")
	require.True(t, page.HasNext)
	require.Equal(t, 4, provider.reads, "read up to the lookahead's page, no further")
}

// An admin e-mail change takes a reason and an approver of any length: the stored audit payload is text (#237 A-O23).
func TestEmailChangeTakesLongReasonsAndApprovers(t *testing.T) {
	organization := strings.Repeat("o", 300)
	command, err := newEmailCommand(uuid.New(), "new@example.test", strings.Repeat("r", 600),
		EmailApprover{Name: strings.Repeat("n", 200), Role: strings.Repeat("x", 200), Organization: &organization})
	require.NoError(t, err)
	require.Len(t, command.details.Reason, 600)
}
