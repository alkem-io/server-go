package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type UploadAuthorization struct {
	Bucket               uuid.UUID
	BucketMax, Used      int64
	Quota                *int64
	BucketMIME, FlowMIME []string
	Readable, Writable   bool
	HasProfile           bool
	Constraints          []VisualConstraint
}

type UploadRepository interface {
	ActorDelegationRepository
	UploadAuthorization(ctx context.Context, owner uuid.UUID, privilege string, visual bool) (UploadAuthorization, error)
	DocumentUploadTarget(ctx context.Context, document uuid.UUID, mime string) (DocumentUploadTarget, error)
}

type UploadService struct {
	Repository  UploadRepository
	Signer      UploadTokenSigner
	MaxFileSize int64
}

type UploadAuthorizationToken struct {
	Token, URL  string
	ExpiresAt   time.Time
	MaxSize     int64
	AllowedMIME []string
}

type UploadRequest struct {
	Owner       uuid.UUID
	MIME        string
	Size        int64
	Action      UploadAction
	Destination *UploadDestination
	DisplayName *string
	OnBehalfOf  *uuid.UUID
}

func (s *UploadService) Request(ctx context.Context, input UploadRequest) (UploadAuthorizationToken, error) {
	if input.Action == UploadStageMedia {
		return UploadAuthorizationToken{}, domain.ErrInvalid
	}
	actor := ActorFrom(ctx)
	if err := validateUploadRequest(actor, input); err != nil {
		return UploadAuthorizationToken{}, err
	}
	identity, err := ResolveActingIdentity(ctx, s.Repository, input.OnBehalfOf)
	if err != nil {
		return UploadAuthorizationToken{}, err
	}
	acting, err := ActAs(ctx, identity)
	if err != nil {
		return UploadAuthorizationToken{}, err
	}
	return s.request(acting, input, nil)
}

func (s *UploadService) RequestMatrixMedia(ctx context.Context, mime string, size int64, limits FileBucketLimits) (UploadAuthorizationToken, error) {
	input := UploadRequest{Owner: VerdictActor(ctx), MIME: mime, Size: size, Action: UploadStageMedia}
	actor := ActorFrom(ctx)
	if err := validateUploadRequest(actor, input); err != nil {
		return UploadAuthorizationToken{}, err
	}
	if actor.Requester != actor.Effective {
		return UploadAuthorizationToken{}, ErrDelegationUnsupported
	}
	return s.request(ctx, input, &limits)
}

func (s *UploadService) request(ctx context.Context, input UploadRequest, limits *FileBucketLimits) (UploadAuthorizationToken, error) {
	actor := ActorFrom(ctx)
	claim := UploadClaims{Owner: input.Owner, Requester: actor.Requester, Effective: actor.Effective,
		Attributed: AttributedActor(ctx), Action: input.Action}
	privilege, destinationPolicy, err := uploadGrantPrivilege(input)
	if err != nil {
		return UploadAuthorizationToken{}, err
	}
	policy, err := s.Repository.UploadAuthorization(ctx, input.Owner, privilege, len(destinationPolicy.constraints) > 0)
	if err != nil {
		return UploadAuthorizationToken{}, err
	}
	// An owner the caller may write is no secret to them: a write grant without READ (the platform's FILE_UPLOAD)
	// still admits the upload. Only an owner neither readable nor writable is hidden as NOT_FOUND.
	if !policy.Readable && !policy.Writable {
		return UploadAuthorizationToken{}, domain.ErrNotFound
	}
	if !policy.Writable {
		return UploadAuthorizationToken{}, domain.ErrForbidden
	}
	claim.Bucket = policy.Bucket
	replacementSize, err := s.bindGrantTarget(ctx, input, destinationPolicy, policy, &claim)
	if err != nil {
		return UploadAuthorizationToken{}, err
	}
	if replacementSize != nil {
		// The requested format passed the same-kind check. Grant that format only.
		policy.FlowMIME = []string{input.MIME}
	}
	claim.MaxSize, claim.AllowedMIME, err = s.requestLimits(policy, input.MIME, input.Size, limits, replacementSize)
	if err != nil {
		return UploadAuthorizationToken{}, err
	}
	if claim.FileID == uuid.Nil {
		claim.FileID, err = uuid.NewV7()
		if err != nil {
			return UploadAuthorizationToken{}, err
		}
	}
	now := time.Now().UTC()
	token, err := s.Signer.SignUpload(ctx, claim, now)
	if err != nil {
		return UploadAuthorizationToken{}, err
	}
	return UploadAuthorizationToken{Token: token, URL: "/api/storage/" + claim.Bucket.String() + "/files",
		ExpiresAt: now.Add(UploadTokenTTL).Truncate(time.Second), MaxSize: claim.MaxSize, AllowedMIME: claim.AllowedMIME}, nil
}

func validateUploadRequest(actor ActorContext, input UploadRequest) error {
	if actor.Anonymous || actor.Effective == uuid.Nil || actor.Requester == uuid.Nil {
		return domain.ErrForbidden
	}
	if err := ValidateContinuationIdentity(ActingIdentity{Requester: actor.Requester, Effective: actor.Effective}); err != nil {
		return err
	}
	if input.Owner == uuid.Nil || input.Size < 0 || input.MIME == "" {
		return domain.ErrInvalid
	}
	return nil
}

func (s *UploadService) bindGrantTarget(ctx context.Context, input UploadRequest, destinationPolicy attachmentPolicy, policy UploadAuthorization, claim *UploadClaims) (*int64, error) {
	switch input.Action {
	case UploadCreateAndAttach:
		destination, err := admittedUploadDestination(*input.Destination, destinationPolicy, policy)
		if err != nil {
			return nil, err
		}
		claim.Destination = &destination
	case UploadReplaceContent:
		target, err := s.Repository.DocumentUploadTarget(ctx, input.Owner, input.MIME)
		if err != nil {
			return nil, err
		}
		if err := target.Admit(input.MIME, input.Size); err != nil {
			return nil, err
		}
		if target.Bucket != policy.Bucket {
			return nil, domain.ErrInvalid
		}
		claim.FileID = target.File
		if input.DisplayName != nil {
			name := strings.TrimSpace(*input.DisplayName)
			if err := validateDisplayName(name); err != nil {
				return nil, err
			}
			claim.DisplayName = &name
		}
		return &target.Size, nil
	case UploadStageMedia:
		claim.Purpose = MatrixUploadPurpose
	}
	return nil, nil
}

func uploadGrantPrivilege(input UploadRequest) (string, attachmentPolicy, error) {
	switch input.Action {
	case UploadCreateAndAttach:
		if input.Destination != nil {
			destinationPolicy, ok := uploadDestinationPolicy(input.Destination.Slot)
			if ok && destinationPolicy.carries(input.Destination.Attachment(input.Owner, uuid.Nil)) {
				return destinationPolicy.privilege, destinationPolicy, nil
			}
		}
	case UploadReplaceContent:
		if input.Destination == nil {
			return privilegeUpdate, attachmentPolicy{}, nil
		}
	case UploadStageMedia:
		return attachmentPolicies["attachment"].privilege, attachmentPolicy{}, nil
	}
	return "", attachmentPolicy{}, domain.ErrInvalid
}

func admittedUploadDestination(destination UploadDestination, destinationPolicy attachmentPolicy, policy UploadAuthorization) (UploadDestination, error) {
	destination.Constraints = nil
	if len(destinationPolicy.constraints) == 0 {
		return destination, nil
	}
	if destination.Slot != "gallery" && !policy.HasProfile {
		return UploadDestination{}, domain.ErrInvalid
	}
	for _, limit := range policy.Constraints {
		if slices.Contains(destinationPolicy.constraints, limit.Name) {
			destination.Constraints = append(destination.Constraints, limit)
		}
	}
	if len(destination.Constraints) == 0 {
		return UploadDestination{}, fmt.Errorf("visual constraints unavailable for %s: %w", destination.Slot, domain.ErrInvalid)
	}
	return destination, nil
}

func (s *UploadService) requestLimits(policy UploadAuthorization, mime string, size int64, limits *FileBucketLimits, replacement *int64) (int64, []string, error) {
	if limits == nil {
		return uploadLimits(policy, s.MaxFileSize, mime, size, replacement)
	}
	policy.BucketMax, policy.BucketMIME, policy.FlowMIME = limits.MaxSize, nil, limits.AllowedMIME
	return uploadLimits(policy, limits.MaxSize, mime, size, replacement)
}

func uploadLimits(policy UploadAuthorization, flowMax int64, mime string, size int64, replacement *int64) (int64, []string, error) {
	if flowMax <= 0 || policy.BucketMax <= 0 {
		return 0, nil, fmt.Errorf("upload limits are not configured: %w", domain.ErrInvalid)
	}
	allowed := make([]string, 0, len(policy.FlowMIME))
	for _, item := range policy.FlowMIME {
		if len(policy.BucketMIME) == 0 || slices.Contains(policy.BucketMIME, item) {
			allowed = append(allowed, item)
		}
	}
	if len(allowed) == 0 || !slices.Contains(allowed, mime) {
		return 0, nil, &ValidationError{Message: "MIME_NOT_ALLOWED", Cause: domain.ErrInvalid}
	}
	maxSize := min(flowMax, policy.BucketMax)
	if size > maxSize {
		return 0, nil, &ValidationError{Message: "FILE_TOO_LARGE", Cause: domain.ErrInvalid}
	}
	charge := size
	if replacement != nil {
		charge = max(0, size-*replacement)
	}
	if replacement != nil && charge == 0 {
		return maxSize, allowed, nil
	}
	if (FileBucketPolicy{Quota: policy.Quota, Used: policy.Used}).AdmitQuota(charge) != nil {
		return 0, nil, &ValidationError{Message: "QUOTA_EXCEEDED", Cause: domain.ErrInvalid}
	}
	return maxSize, allowed, nil
}
