package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

type uploadGrantRepository struct {
	ActorDelegationRepository // These fixtures exercise policy after acting identity admission.
	policy                    UploadAuthorization
	document                  DocumentUploadTarget
	policyErr                 error
	documentErr               error
}

func (r *uploadGrantRepository) UploadAuthorization(context.Context, uuid.UUID, string, bool) (UploadAuthorization, error) {
	return r.policy, r.policyErr
}

func (r *uploadGrantRepository) DocumentUploadTarget(context.Context, uuid.UUID, string) (DocumentUploadTarget, error) {
	return r.document, r.documentErr
}

type uploadGrantSigning func(UploadClaims) (string, error)

func (s uploadGrantSigning) SignUpload(_ context.Context, claims UploadClaims, _ time.Time) (string, error) {
	return s(claims)
}

func TestUploadGrantIssueRefusesUnadmittedActionsAndLimits(t *testing.T) {
	owner, actor := uuid.New(), uuid.New()
	const mime = "image/png"
	policy := UploadAuthorization{Bucket: owner, BucketMax: 500, BucketMIME: []string{mime}, FlowMIME: []string{mime},
		Readable: true, Writable: true}
	request := UploadRequest{Owner: owner, Action: UploadCreateAndAttach, MIME: mime, Size: 100,
		Destination: &UploadDestination{Slot: "avatar"}}
	ctx := WithActor(t.Context(), ActorContext{Requester: actor, Effective: actor})
	unavailable := errors.New("upload dependency unavailable")

	tests := []struct {
		name   string
		change func(*UploadRequest, *uploadGrantRepository)
		want   error
	}{
		{"unknown destination", func(req *UploadRequest, _ *uploadGrantRepository) {
			req.Destination = &UploadDestination{Slot: "unknown"}
		}, domain.ErrInvalid},
		{"missing profile", func(_ *UploadRequest, _ *uploadGrantRepository) {}, domain.ErrInvalid},
		{"missing constraints", func(_ *UploadRequest, repo *uploadGrantRepository) { repo.policy.HasProfile = true }, domain.ErrInvalid},
		{"repository unavailable", func(_ *UploadRequest, repo *uploadGrantRepository) { repo.policyErr = unavailable }, unavailable},
		{"missing bucket limits", func(req *UploadRequest, repo *uploadGrantRepository) {
			req.Destination = &UploadDestination{Slot: "attachment"}
			repo.policy.BucketMax = 0
		}, domain.ErrInvalid},
		{"unavailable replacement target", func(req *UploadRequest, repo *uploadGrantRepository) {
			req.Action, req.Destination = UploadReplaceContent, nil
			repo.documentErr = unavailable
		}, unavailable},
		{"wrong replacement bucket", func(req *UploadRequest, repo *uploadGrantRepository) {
			req.Action, req.Destination, req.MIME = UploadReplaceContent, nil, "application/rtf"
			repo.document = DocumentUploadTarget{File: uuid.New(), Bucket: uuid.New(), Engine: engineWOPI,
				DocType: "office_text", Size: 5, MaxSize: 500}
		}, domain.ErrInvalid},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := request
			repo := uploadGrantRepository{policy: policy}
			test.change(&input, &repo)
			service := UploadService{Repository: &repo, MaxFileSize: 500,
				Signer: uploadGrantSigning(func(UploadClaims) (string, error) {
					t.Fatal("a refused request is never signed")
					return "", nil
				})}
			_, err := service.request(ctx, input, nil)
			require.ErrorIs(t, err, test.want)
		})
	}
	service := UploadService{Repository: &uploadGrantRepository{policy: policy}, MaxFileSize: 500,
		Signer: uploadGrantSigning(func(UploadClaims) (string, error) { return "", unavailable })}
	request.Destination = &UploadDestination{Slot: "inline"}
	_, err := service.request(ctx, request, nil)
	require.ErrorIs(t, err, unavailable)
	staged := request
	staged.Action = UploadStageMedia
	_, err = service.Request(ctx, staged)
	require.ErrorIs(t, err, domain.ErrInvalid)

	request.Owner = uuid.Nil
	_, err = service.Request(ctx, request)
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = service.Request(t.Context(), request)
	require.ErrorIs(t, err, domain.ErrForbidden)
}

func TestUploadGrantCanShrinkExistingOfficeContentAtQuota(t *testing.T) {
	actor, owner := uuid.New(), uuid.New()
	ctx := WithActor(t.Context(), ActorContext{Requester: actor, Effective: actor})
	const mime = "application/rtf"
	closed := int64(0)
	repo := &uploadGrantRepository{
		policy: UploadAuthorization{Bucket: owner, BucketMax: 500, BucketMIME: []string{mime},
			Quota: &closed, Used: 100, Readable: true, Writable: true},
		document: DocumentUploadTarget{File: uuid.New(), Bucket: owner, Engine: engineWOPI,
			DocType: "office_text", Size: 100, MaxSize: 500},
	}
	service := UploadService{Repository: repo, MaxFileSize: 500,
		Signer: uploadGrantSigning(func(claims UploadClaims) (string, error) {
			require.Equal(t, repo.document.File, claims.FileID)
			require.Equal(t, []string{mime}, claims.AllowedMIME)
			return "replace", nil
		})}
	grant, err := service.request(ctx, UploadRequest{Owner: owner, Action: UploadReplaceContent, MIME: mime, Size: 50}, nil)
	require.NoError(t, err)
	require.Equal(t, "replace", grant.Token)
}

func TestUploadAspectRefusesUnknownAndUnmeasuredImages(t *testing.T) {
	_, err := (UploadDestination{Slot: "unknown"}).UploadAspect("image/png", 64, 64)
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = (UploadDestination{Slot: "avatar"}).UploadAspect("image/png", 0, 0)
	require.ErrorIs(t, err, domain.ErrInvalid)
}

// TestUploadGrantAdmitsAWritableOwnerTheCallerCannotRead covers the platform's FILE_UPLOAD grant: a
// registered user writes forum images to an owner they cannot READ. Only an owner neither readable nor writable stays
// hidden, and a readable owner without the write grant is still FORBIDDEN.
func TestUploadGrantAdmitsAWritableOwnerTheCallerCannotRead(t *testing.T) {
	owner, actor := uuid.New(), uuid.New()
	const mime = "image/png"
	ctx := WithActor(t.Context(), ActorContext{Requester: actor, Effective: actor})
	for _, test := range []struct {
		name               string
		readable, writable bool
		want               error
	}{
		{"readable and writable", true, true, nil},
		{"writable only", false, true, nil},
		{"readable only", true, false, domain.ErrForbidden},
		{"neither", false, false, domain.ErrNotFound},
	} {
		for _, slot := range []string{"inline", "attachment"} {
			t.Run(test.name+"/"+slot, func(t *testing.T) {
				policy := UploadAuthorization{Bucket: owner, BucketMax: 500, BucketMIME: []string{mime}, FlowMIME: []string{mime},
					Readable: test.readable, Writable: test.writable}
				var signed *UploadClaims
				service := UploadService{Repository: &uploadGrantRepository{policy: policy}, MaxFileSize: 500,
					Signer: uploadGrantSigning(func(claims UploadClaims) (string, error) {
						signed = &claims
						return "token", nil
					})}
				grant, err := service.request(ctx, UploadRequest{Owner: owner, Action: UploadCreateAndAttach, MIME: mime, Size: 100,
					Destination: &UploadDestination{Slot: slot}}, nil)
				if test.want != nil {
					require.ErrorIs(t, err, test.want)
					require.Nil(t, signed, "a refused request is never signed")
					return
				}
				require.NoError(t, err)
				require.Equal(t, "token", grant.Token)
				require.NotNil(t, signed)
				require.Equal(t, owner, signed.Owner)
				require.Equal(t, owner, signed.Bucket)
				require.Equal(t, actor, signed.Effective)
			})
		}
	}
}
