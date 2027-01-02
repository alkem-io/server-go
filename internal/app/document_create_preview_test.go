package app

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// commitHooks is a creation whose after-commit callbacks the test runs itself.
type commitHooks struct {
	DocumentCreationRepository
	hooks []func(context.Context)
}

func (c *commitHooks) AfterCommit(hook func(context.Context)) { c.hooks = append(c.hooks, hook) }

// fakeCollabPreview is the collaboration service's offer of a missing preview.
type fakeCollabPreview struct {
	offered chan context.Context
	release chan struct{}
}

func (f fakeCollabPreview) EncodeMemo(context.Context, string) ([]byte, error) { return nil, nil }

func (f fakeCollabPreview) PublishMissingPreview(ctx context.Context, _ uuid.UUID) error {
	f.offered <- ctx
	<-f.release
	return nil
}

// A request cancelled right after the creation commits does not lose the document's initial preview, the offer does not hold
// the response of the request either, and the offer ends with the service's lifetime (alkem-io/server-go#237).
func TestCreationPreviewOffersOutliveTheRequestAndEndWithTheService(t *testing.T) {
	offered, release := make(chan context.Context, 2), make(chan struct{})
	t.Cleanup(func() { close(release) })
	service := &DocumentService{
		Preview: func(ctx context.Context, _ uuid.UUID) {
			offered <- ctx
			<-release
		},
		CollabContent: fakeCollabPreview{offered: offered, release: release},
	}
	for _, engine := range []string{engineWOPI, engineYjs} {
		t.Run(engine, func(t *testing.T) {
			lifetime, end := context.WithCancel(t.Context())
			defer end()
			service.Lifetime = lifetime
			creation := &commitHooks{}
			service.scheduleDocumentPreview(creation, uuid.New(), engine, true)
			require.Len(t, creation.hooks, 1)
			request, cancel := context.WithCancel(t.Context())
			cancel() // the request ends in the window after the commit
			returned := make(chan struct{})
			go func() {
				creation.hooks[0](request)
				close(returned)
			}()
			select {
			case <-returned:
			case <-time.After(5 * time.Second):
				t.Fatal("the offer held the response of the request")
			}
			select {
			case offer := <-offered:
				require.NoError(t, offer.Err(), "the cancelled request does not cancel its offer")
				end()
				select {
				case <-offer.Done():
				case <-time.After(5 * time.Second):
					t.Fatal("the offer outlived the service")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the offer was not made")
			}
		})
	}
}
