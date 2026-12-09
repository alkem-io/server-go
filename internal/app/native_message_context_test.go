package app

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

type nativeContextRepository struct {
	seen []ActorContext
}

func (r *nativeContextRepository) WriteNativeMessage(ctx context.Context, _ NativeMessageCommand) (MessageWriteResult, error) {
	r.seen = append(r.seen, ActorFrom(ctx))
	return MessageWriteResult{}, domain.ErrUnavailable
}

func (r *nativeContextRepository) QueueNativeState(ctx context.Context, _ []MessageWrite) ([]MessageWriteResult, error) {
	r.seen = append(r.seen, ActorFrom(ctx))
	return nil, domain.ErrUnavailable
}

func TestNativeMessageRequiresCompleteActingIdentity(t *testing.T) {
	requester, effective := uuid.New(), uuid.New()
	operations := map[string]func(context.Context, *NativeMessageService) error{
		"send": func(ctx context.Context, s *NativeMessageService) error {
			_, err := s.Send(ctx, SendMessageInput{TransactionID: "intent"})
			return err
		},
		"edit": func(ctx context.Context, s *NativeMessageService) error {
			_, err := s.Edit(ctx, EditMessageInput{TransactionID: "intent"})
			return err
		},
		"reaction": func(ctx context.Context, s *NativeMessageService) error {
			_, err := s.AddReaction(ctx, AddReactionInput{TransactionID: "intent"})
			return err
		},
		"remove reaction": func(ctx context.Context, s *NativeMessageService) error {
			_, err := s.RemoveReaction(ctx, RemoveReactionInput{TransactionID: "intent"})
			return err
		},
		"redact": func(ctx context.Context, s *NativeMessageService) error {
			_, err := s.Redact(ctx, RedactMessageInput{TransactionID: "intent"})
			return err
		},
		"state": func(ctx context.Context, s *NativeMessageService) error {
			_, err := s.QueueState(ctx, []MessageWrite{{RecordID: uuid.New()}})
			return err
		},
	}
	for name, operation := range operations {
		t.Run(name, func(t *testing.T) {
			repository := &nativeContextRepository{}
			service := &NativeMessageService{Repository: repository, Controls: repository}
			ctx := WithMessageIdentity(context.Background(), MessageIdentity{Transport: MessageTransportMatrix, DeviceID: "device",
				Authority: MessageAuthorityBearer,
				GrantRef:  &DeviceGrantRef{ClientID: "client", ConsentRequestID: uuid.New()}})
			for _, actor := range []ActorContext{
				{}, {Requester: requester}, {Effective: effective},
				{Requester: requester, Effective: effective, Anonymous: true},
			} {
				require.ErrorIs(t, operation(WithActor(ctx, actor), service), domain.ErrForbidden)
			}
			require.Empty(t, repository.seen, "an incomplete identity must not enter a repository intent")
			actor := ActorContext{Requester: requester, Effective: effective}
			require.ErrorIs(t, operation(WithActor(ctx, actor), service), domain.ErrUnavailable)
			require.Equal(t, []ActorContext{actor}, repository.seen)
			if name == "state" {
				service.Controls = nil
				require.ErrorIs(t, operation(WithActor(ctx, actor), service), domain.ErrKindUnbound)
				require.Equal(t, []ActorContext{actor}, repository.seen)
			}
		})
	}
}

func TestNativeMessageRefusesMixedDeviceAuthoritiesBeforeRepository(t *testing.T) {
	grant := &DeviceGrantRef{ClientID: "client", ConsentRequestID: uuid.New()}
	for _, test := range []struct {
		name     string
		identity MessageIdentity
		admitted bool
	}{
		{"bearer", MessageIdentity{Transport: MessageTransportMatrix, DeviceID: "device", Authority: MessageAuthorityBearer, GrantRef: grant}, true},
		{"platform session", MessageIdentity{Transport: MessageTransportMatrix, DeviceID: uuid.NewString(), Authority: MessageAuthorityPlatformSession}, true},
		{"unbound authority", MessageIdentity{Transport: MessageTransportMatrix, DeviceID: "device", GrantRef: grant}, false},
		{"unknown authority", MessageIdentity{Transport: MessageTransportMatrix, DeviceID: "device", Authority: MessageAuthority(255), GrantRef: grant}, false},
		{"bearer without family", MessageIdentity{Transport: MessageTransportMatrix, DeviceID: "device", Authority: MessageAuthorityBearer}, false},
		{"platform with family", MessageIdentity{Transport: MessageTransportMatrix, DeviceID: "device", Authority: MessageAuthorityPlatformSession, GrantRef: grant}, false},
		{"platform with empty family", MessageIdentity{Transport: MessageTransportMatrix, DeviceID: "device", Authority: MessageAuthorityPlatformSession, GrantRef: &DeviceGrantRef{}}, false},
		{"platform without device", MessageIdentity{Transport: MessageTransportMatrix, Authority: MessageAuthorityPlatformSession}, false},
		{"platform with service", MessageIdentity{Transport: MessageTransportMatrix, DeviceID: "device", Authority: MessageAuthorityPlatformSession, ServiceActorID: uuid.New()}, false},
		{"server with bearer authority and device", MessageIdentity{Transport: MessageTransportServer, DeviceID: "device", Authority: MessageAuthorityBearer, GrantRef: grant}, false},
		{"server service", MessageIdentity{Transport: MessageTransportServer, ServiceActorID: uuid.New()}, true},
		{"server with platform authority", MessageIdentity{Transport: MessageTransportServer, ServiceActorID: uuid.New(), Authority: MessageAuthorityPlatformSession}, false},
		{"import", MessageIdentity{Transport: "import", ServiceActorID: uuid.New()}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository := &nativeContextRepository{}
			service := &NativeMessageService{Repository: repository, Controls: repository}
			actor := ActorContext{Requester: uuid.New(), Effective: uuid.New()}
			ctx := WithMessageIdentity(WithActor(t.Context(), actor), test.identity)
			_, err := service.Send(ctx, SendMessageInput{TransactionID: "authority-intent"})
			if test.admitted {
				require.ErrorIs(t, err, domain.ErrUnavailable)
				require.Equal(t, []ActorContext{actor}, repository.seen)
			} else {
				require.ErrorIs(t, err, domain.ErrForbidden)
				require.Empty(t, repository.seen)
			}
		})
	}
}
