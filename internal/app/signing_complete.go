package app

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

// SigningEnd is how an attempt ends: the end, and the journey and deadline it was decided on, which must still hold.
type SigningEnd struct {
	ID           uuid.UUID
	Journey, End string
	Past         bool
}

// OverdueAttempt is a pending attempt past its deadline, with the journey it was read in.
type OverdueAttempt struct {
	ID      uuid.UUID
	Journey string
}

// signingEnds is the end the gateway's own terminal answers have; a failure whose reason is listed ends expired.
var signingEnds = map[string]string{"completed": "valid", "declined": "cancelled", "failed": "failed",
	"failed:authorization_expired": "expired", "failed:session_expired": "expired"}

// signingEnd is the one reading of a pending attempt, which reads and ends share: past its deadline it is expired
// whatever its journey reached; before it, a journey that ended ends it. No end while it runs, or once it has ended.
func (a Attestation) signingEnd() (end string, over bool) {
	if a.Status != "pending" {
		return "", false
	}
	if a.Past {
		return "expired", true
	}
	if end, over = signingEnds[a.Journey+":"+a.JourneyReason]; !over {
		end, over = signingEnds[a.Journey]
	}
	return end, over
}

// asRead is the attempt as its reader sees it: what an end would write, except that valid is served only once it is recorded.
func (a Attestation) asRead() Attestation {
	if end, over := a.signingEnd(); over && end != "valid" {
		a.Status = end
	}
	return a
}

// CompleteSignature ends the caller's own content signature when its journey is over: CONTRIBUTE on the subject is
// its one gate. It answers the attempt through the normal read, READ on the subject, and nil without it.
func (s *DocumentService) CompleteSignature(ctx context.Context, id uuid.UUID) (*Attestation, error) {
	actor := VerdictActor(ctx)
	attempt, err := s.Signing.Attestation(ctx, id)
	if err == nil && (attempt.Kind != "trust.content_signature" || attempt.Issuer == nil || *attempt.Issuer != actor) {
		err = domain.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if contribute, err := s.Guard.CheckPrivilege(ctx, actor, attempt.Subject, credential.PrivilegeContribute()); err != nil || !contribute {
		return nil, cmp.Or(err, domain.ErrForbidden)
	}
	if end, over := attempt.signingEnd(); over {
		if _, err := s.Signing.EndSigningAttempt(ctx, SigningEnd{ID: id, Journey: attempt.Journey, End: end, Past: attempt.Past}); err != nil {
			return nil, err
		}
	}
	if readable, err := s.Guard.CheckPrivilege(ctx, actor, attempt.Subject, credential.PrivilegeRead()); err != nil || !readable {
		return nil, err
	}
	if attempt, err = s.Signing.Attestation(ctx, id); err != nil {
		return nil, err
	}
	read := attempt.asRead()
	return &read, nil
}

// ExpireSigningAttempts is the attestation family of the retention sweeper: each pending attempt past its deadline
// ends expired, one attempt's failure not holding the others back.
func ExpireSigningAttempts(signing SigningRepository) func(context.Context) error {
	return func(ctx context.Context) error {
		_, err := sweepPages(ctx, signing.OverdueSigningAttempts,
			func(ctx context.Context, attempt OverdueAttempt) (bool, error) {
				ended, err := signing.EndSigningAttempt(ctx, SigningEnd{ID: attempt.ID, Journey: attempt.Journey, End: "expired", Past: true})
				if err != nil {
					err = fmt.Errorf("expire signing attempt %s: %w", attempt.ID, err)
				}
				return ended, err
			})
		return err
	}
}

// SigningClaims is the gateway's evidence as it stores it, nil when it holds no JSON record.
func SigningClaims(evidence string) []byte {
	record, err := base64.StdEncoding.DecodeString(evidence)
	if err != nil || !json.Valid(record) || string(record) == "null" {
		return nil
	}
	return record
}

// DocumentPage is where a return lands: the document's URL, its ancestors read to build it. An Office or PDF
// document of a post has no handle, so no URL of its own, and lands on its post's page, where it shows.
func (s *BootService) DocumentPage(ctx context.Context, document uuid.UUID) (string, error) {
	node, headers, err := s.Node(ctx, document, SpaceSelection{Fields: []string{"url"}, Can: []string{}, Parents: true})
	var page *string
	if err == nil && node != nil {
		if page = node.URL(headers); page == nil && node.ParentID != nil && headers[*node.ParentID] != nil {
			page = headers[*node.ParentID].URL(headers)
		}
	}
	if err == nil && page == nil {
		err = fmt.Errorf("document %s has no page: %w", document, domain.ErrNotFound)
	}
	if err != nil {
		return "", err
	}
	return *page, nil
}
