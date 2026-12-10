package app

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
)

// FileAttachment is one attachFile: the owner's occurrence of the file at its destination, with the values that destination carries.
type FileAttachment struct {
	Owner, File              uuid.UUID
	Destination, DisplayName string
	SortOrder                *int
	Alt                      *string
	AspectRatio              *float64
	AvatarRepair             *audit.Write
}

// AttachableFile is what attachFile and detachFile decide from, read in their transaction: the owner verdicts (READ and the
// destination's privilege), the bound actor's one file READ verdict, the file's bucket, type and measured image, the platform's slot
// constraints and the owner's present uses of the file.
type AttachableFile struct {
	OwnerReadable, OwnerAllowed  bool
	Live, CanRead, InOwnerBucket bool
	Mime                         string
	ImageWidth, ImageHeight      int
	Constraints                  []VisualConstraint
	HasProfile                   bool
	SlotFile                     uuid.UUID
	InGallery, OwnerRow          bool
}

// VisualConstraint is one of the platform's declared image slot limits (platform.options.visual_constraints).
type VisualConstraint struct {
	Name           string   `json:"name"`
	MinWidth       int      `json:"minWidth"`
	MaxWidth       int      `json:"maxWidth"`
	MinHeight      int      `json:"minHeight"`
	MaxHeight      int      `json:"maxHeight"`
	MinAspectRatio float64  `json:"minAspectRatio"`
	MaxAspectRatio float64  `json:"maxAspectRatio"`
	AllowedTypes   []string `json:"allowedTypes"`
}

// attachmentPolicy holds the privilege and visual constraints for a destination
// (avatar, banner, banner_wide and card their own, gallery media_gallery_image or media_gallery_video by the file's
// type); changing an image needs UPDATE on its owner; an attachment needs what
// legacy's plain bucket upload needed, FILE_UPLOAD (storage.bucket.resolver.mutations.ts:46-51).
type attachmentPolicy struct {
	privilege   string
	constraints []string
}

var attachmentPolicies = map[string]attachmentPolicy{
	"avatar": {"UPDATE", []string{"avatar"}}, "banner": {"UPDATE", []string{"banner"}},
	"banner_wide": {"UPDATE", []string{"banner_wide"}}, "card": {"UPDATE", []string{"card"}},
	"gallery":    {"UPDATE", []string{"media_gallery_image", "media_gallery_video"}},
	"attachment": {"FILE_UPLOAD", nil},
}

func uploadDestinationPolicy(slot string) (attachmentPolicy, bool) {
	if slot == "inline" {
		slot = "attachment"
	}
	policy, ok := attachmentPolicies[slot]
	return policy, ok
}

// UploadAspect applies the signed slot limits to the actual staged media.
func (d UploadDestination) UploadAspect(mime string, width, height int) (*float64, error) {
	policy, ok := uploadDestinationPolicy(d.Slot)
	if !ok {
		return nil, domain.ErrInvalid
	}
	if len(policy.constraints) == 0 {
		return nil, nil
	}
	if strings.HasPrefix(mime, "image/") && (width <= 0 || height <= 0) {
		return nil, fmt.Errorf("image dimensions are required for %s: %w", d.Slot, domain.ErrInvalid)
	}
	return imageAspect(policy, AttachableFile{Mime: mime, ImageWidth: width, ImageHeight: height, Constraints: d.Constraints}, d.AspectRatio)
}

// FileAttachRepository runs decide on the subject read in one transaction and, when it admits the change, writes it there.
type FileAttachRepository interface {
	AttachFile(ctx context.Context, attachment FileAttachment, privilege string, decide func(AttachableFile) (*float64, error)) (uuid.UUID, error)
	DetachFile(ctx context.Context, owner, file uuid.UUID, destination, privilege string, decide func(AttachableFile) error) error
}

// FileAttachService is attachFile and detachFile: one transaction
// each, the direct reference and the file's owner written or cleared together, no lock.
type FileAttachService struct {
	Repository FileAttachRepository
}

// Attach admits the occurrence when the bound actor may READ the file by the one file verdict and holds the destination's privilege
// on the owner. A new use always belongs to the owner's bucket. An image's ratio is the given one or the image's, within the
// slot's range. Values the destination cannot store are refused, except the required display name: a profile slot carries
// none (file references contract) and an attachment's name is its file's own, as legacy's bucket upload named its document
// (storage.bucket.service.ts:281-303).
func (s *FileAttachService) Attach(ctx context.Context, attachment FileAttachment) (uuid.UUID, error) {
	policy, ok := uploadDestinationPolicy(attachment.Destination)
	repair := attachment.AvatarRepair != nil
	if !ok || attachment.Owner == uuid.Nil || attachment.File == uuid.Nil || !policy.carries(attachment) || repair && attachment.Destination != "avatar" {
		return uuid.Nil, domain.ErrInvalid
	}
	file, err := s.Repository.AttachFile(ctx, attachment, policy.privilege, func(subject AttachableFile) (*float64, error) {
		if repair {
			slot := UploadDestination{Slot: attachment.Destination, Constraints: subject.Constraints}
			_, err := slot.UploadAspect(subject.Mime, subject.ImageWidth, subject.ImageHeight)
			return nil, err
		}
		if err := admits(attachment, subject); err != nil {
			return nil, err
		}
		if policy.constraints == nil {
			return nil, nil
		}
		return imageAspect(policy, subject, attachment.AspectRatio)
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("attach file %s to %s as %s: %w", attachment.File, attachment.Owner, attachment.Destination, err)
	}
	return file, nil
}

// carries: an attachment has no alt or ratio, only a gallery item an order.
func (r attachmentPolicy) carries(attachment FileAttachment) bool {
	images := r.constraints != nil
	return (images || attachment.Alt == nil && attachment.AspectRatio == nil) && (attachment.SortOrder == nil || attachment.Destination == "gallery")
}

// admits checks the owner's verdicts, the file READ verdict and, for a profile slot, a profile to hold it.
func admits(attachment FileAttachment, subject AttachableFile) error {
	if err := ownerAdmits(subject); err != nil {
		return err
	}
	switch {
	case !subject.Live || !subject.CanRead:
		return domain.ErrNotFound
	case attachment.Destination == "inline" && !strings.HasPrefix(subject.Mime, "image/"):
		return domain.ErrInvalid
	case attachmentPolicies[attachment.Destination].constraints != nil && attachment.Destination != "gallery" && !subject.HasProfile:
		return domain.ErrInvalid
	}
	return nil
}

// Detach removes the occurrence under the destination's privilege on the owner; removing a reference needs no file admission.
// An occurrence that is not there is absent.
func (s *FileAttachService) Detach(ctx context.Context, owner, file uuid.UUID, destination string) error {
	policy, ok := attachmentPolicies[destination]
	if !ok || owner == uuid.Nil || file == uuid.Nil {
		return domain.ErrInvalid
	}
	err := s.Repository.DetachFile(ctx, owner, file, destination, policy.privilege, func(subject AttachableFile) error {
		if err := ownerAdmits(subject); err != nil {
			return err
		}
		present := subject.OwnerRow
		switch destination {
		case "gallery":
			present = subject.InGallery
		case "avatar", "banner", "banner_wide", "card":
			present = subject.SlotFile == file
		}
		if !present {
			return domain.ErrNotFound
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("detach file %s from %s as %s: %w", file, owner, destination, err)
	}
	return nil
}

func ownerAdmits(subject AttachableFile) error {
	switch {
	case !subject.OwnerReadable:
		return domain.ErrNotFound
	case !subject.OwnerAllowed:
		return domain.ErrForbidden
	}
	return nil
}

// imageAspect is the image's display ratio: the given one, else the image's width over height rounded to one decimal as legacy
// stored it (visual.resolver.mutations.ts:158-169); either within the slot's range (legacy validateAspectRatio,
// visual.service.ts:321-336), and the image of the slot's type and size limits (validateMimeType, validateImageWidth/Height,
// visual.service.ts:270-312). A file without a measured image keeps no derived ratio.
func imageAspect(policy attachmentPolicy, subject AttachableFile, given *float64) (*float64, error) {
	constraint, err := slotConstraint(policy, subject)
	if err != nil {
		return nil, err
	}
	ratio := given
	if ratio == nil && subject.ImageWidth > 0 && subject.ImageHeight > 0 {
		derived := math.Round(float64(subject.ImageWidth)/float64(subject.ImageHeight)*10) / 10
		ratio = &derived
	}
	if ratio != nil && (*ratio < constraint.MinAspectRatio || *ratio > constraint.MaxAspectRatio) {
		return nil, fmt.Errorf("aspect ratio %v is outside the slot's range %v-%v: %w", *ratio, constraint.MinAspectRatio,
			constraint.MaxAspectRatio, domain.ErrInvalid)
	}
	return ratio, nil
}

// slotConstraint is the destination's declared constraint that allows the file's type, its measured image within the size limits.
func slotConstraint(policy attachmentPolicy, subject AttachableFile) (VisualConstraint, error) {
	for _, candidate := range subject.Constraints {
		if !slices.Contains(policy.constraints, candidate.Name) || !slices.Contains(candidate.AllowedTypes, subject.Mime) {
			continue
		}
		if subject.ImageWidth > 0 && subject.ImageHeight > 0 &&
			(subject.ImageWidth < candidate.MinWidth || subject.ImageWidth > candidate.MaxWidth ||
				subject.ImageHeight < candidate.MinHeight || subject.ImageHeight > candidate.MaxHeight) {
			return VisualConstraint{}, fmt.Errorf("image %dx%d is outside the slot's size: %w", subject.ImageWidth, subject.ImageHeight, domain.ErrInvalid)
		}
		return candidate, nil
	}
	return VisualConstraint{}, fmt.Errorf("type %s is not allowed in the slot: %w", subject.Mime, domain.ErrInvalid)
}
