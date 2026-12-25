package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/identity"
)

var ErrEmailChangeNoChange = errors.New("new email equals current email")

type EmailIdentityProvider interface {
	identity.Provider
	ChangeEmail(context.Context, uuid.UUID, string, string) (*identity.Identity, error)
	InvalidateSessions(context.Context, uuid.UUID) error
}

type EmailChangeService struct {
	Repository IdentityProjectionRepository
	Identities EmailIdentityProvider
	Audit      audit.Repository
}

type EmailChangeResult struct {
	Pending bool
	Email   string
}

type emailCommand struct {
	details    EmailChangeDetails
	entry      *audit.Write
	result     EmailChangeResult
	identityID uuid.UUID
	failure    error
	basis      uuid.UUID // the settlement the starting address was taken from, uuid.Nil when it is the provider's own
}

func validEmail(email string) bool {
	address, err := mail.ParseAddress(email)
	return err == nil && address.Name == "" && address.Address == email
}

func newEmailCommand(subject uuid.UUID, email, reason string, approver EmailApprover) (*emailCommand, error) {
	reason, approver.Name, approver.Role = strings.TrimSpace(reason), strings.TrimSpace(approver.Name), strings.TrimSpace(approver.Role)
	if !validEmail(email) || reason == "" || approver.Name == "" || approver.Role == "" {
		return nil, domain.ErrInvalid
	}
	if utf8.RuneCountInString(reason) > 512 || utf8.RuneCountInString(approver.Name) > 128 || utf8.RuneCountInString(approver.Role) > 128 || approver.Organization != nil && utf8.RuneCountInString(*approver.Organization) > 128 {
		return nil, domain.ErrInvalid
	}
	return &emailCommand{
		details: EmailChangeDetails{NewEmail: email, Reason: reason, Approver: &approver},
		entry:   &audit.Write{Category: audit.CategoryEmailChange, Action: "email_change", SubjectID: &subject, InitiatorRole: audit.InitiatorPlatformAdmin},
	}, nil
}

func (s *EmailChangeService) Change(ctx context.Context, subject uuid.UUID, email, reason string, approver EmailApprover) (*EmailChangeResult, error) {
	command, err := newEmailCommand(subject, email, reason, approver)
	if err != nil {
		return nil, err
	}
	err = s.Repository.WithIdentityRead(ctx, subject, func(ctx context.Context, tx IdentityProjectionTx) error {
		var err error
		command.identityID, err = emailChangeIdentity(ctx, tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	providerContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	current := s.observeAuthority(providerContext, command)
	if command.failure == nil && strings.EqualFold(current.Email, command.details.NewEmail) && current.EmailVerified {
		command.details.OutcomeDetail = "no_change"
		correlation := uuid.New()
		command.entry.CorrelationID = &correlation
		command.entry.Payload, _ = json.Marshal(command.details) // Only strings and optional strings.
		command.entry.Outcome = audit.OutcomeFailed
		if err := s.Audit.Append(ctx, command.entry); err != nil {
			return nil, err
		}
		return nil, ErrEmailChangeNoChange
	}
	if err := s.begin(ctx, subject, command); err != nil {
		return nil, err
	}
	var observed *identity.Identity
	if command.failure != nil {
		command.entry.Outcome = audit.OutcomeFailed
	} else {
		observed, err = s.confirmAndObserve(providerContext, command, current)
		if err != nil {
			return s.projectionFailure(ctx, command, err)
		}
	}
	if err := s.finish(ctx, subject, command, observed); err != nil {
		return s.projectionFailure(ctx, command, err)
	}
	if command.failure != nil {
		return nil, command.failure
	}
	if command.result.Pending {
		return &command.result, nil
	}
	return s.invalidateAndRecord(ctx, command)
}

func (s *EmailChangeService) observeAuthority(ctx context.Context, command *emailCommand) *identity.Identity {
	current, err := s.Identities.Identity(ctx, command.identityID)
	if err == nil && (current == nil || current.Email == "") {
		err = domain.ErrInvalid
	}
	if err == nil {
		command.details.OldEmail, command.basis, err = s.startingAddress(ctx, *command.entry.SubjectID, current)
	}
	if err != nil {
		command.failure, command.details.OutcomeDetail = err, "identity_unavailable"
	}
	return current
}

// startingAddress is the address the change starts from: the provider's, unless an earlier attempt left its new address
// there unverified. That attempt took the original address with it, and its failed outcome, the subject's newest
// settlement of an email change, names it; the settlement is returned with the address, for begin to check it still is the
// newest inside its own transaction.
func (s *EmailChangeService) startingAddress(ctx context.Context, subject uuid.UUID, current *identity.Identity) (string, uuid.UUID, error) {
	if current.EmailVerified {
		return current.Email, uuid.Nil, nil
	}
	settled, err := s.Audit.FindLatestEmailChangeSettlement(ctx, subject)
	if errors.Is(err, domain.ErrNotFound) {
		return current.Email, uuid.Nil, nil
	}
	if err != nil {
		return "", uuid.Nil, err
	}
	var details EmailChangeDetails
	if settled.Outcome == audit.OutcomeFailed && json.Unmarshal(settled.Payload, &details) == nil &&
		details.NewEmail == current.Email && details.OldEmail != "" {
		return details.OldEmail, settled.ID, nil
	}
	return current.Email, uuid.Nil, nil // the newest settlement completed a change: the provider's address is confirmed
}

func (s *EmailChangeService) begin(ctx context.Context, subject uuid.UUID, command *emailCommand) error {
	var err error
	command.entry.Payload, err = json.Marshal(command.details)
	if err != nil {
		return err
	}
	return s.Repository.WithIdentityWrite(ctx, subject, func(ctx context.Context, tx IdentityProjectionTx) error {
		identityID, err := emailChangeIdentity(ctx, tx)
		if err != nil {
			return err
		}
		if identityID != command.identityID {
			return domain.ErrConflict
		}
		unfinished, err := tx.UnfinishedEmailChange(ctx)
		if err != nil {
			return err
		}
		if unfinished != nil {
			return fmt.Errorf("an email change is already unfinished: %w", domain.ErrConflict)
		}
		if command.basis != uuid.Nil { // the starting address came from a settlement: another change that settled since makes it stale
			latest, err := tx.Audit().FindLatestEmailChangeSettlement(ctx, subject)
			if err != nil {
				return err
			}
			if latest.ID != command.basis {
				return fmt.Errorf("the email change this one continues was settled meanwhile: %w", domain.ErrConflict)
			}
		}
		return tx.Audit().BeginIntent(ctx, command.entry)
	})
}

func (s *EmailChangeService) finish(ctx context.Context, subject uuid.UUID, command *emailCommand, observed *identity.Identity) error {
	return s.Repository.WithIdentityWrite(ctx, subject, func(ctx context.Context, tx IdentityProjectionTx) error {
		identityID, err := tx.IdentityID(ctx)
		if err != nil {
			return err
		}
		if identityID != command.identityID {
			return domain.ErrConflict
		}
		if command.failure == nil && !command.result.Pending {
			_, err := CompleteEmailChangeLocked(ctx, tx, *command.entry.CorrelationID, func(ctx context.Context) (*identity.Identity, error) {
				return observed, ctx.Err()
			})
			return err
		}
		return appendEmailOutcome(ctx, tx, command)
	})
}

func appendEmailOutcome(ctx context.Context, tx IdentityProjectionTx, command *emailCommand) error {
	unfinished, err := tx.UnfinishedEmailChange(ctx)
	if err != nil {
		return err
	}
	if unfinished == nil || *unfinished != *command.entry.CorrelationID {
		return domain.ErrConflict
	}
	return tx.Audit().Append(ctx, command.entry)
}

func (s *EmailChangeService) invalidateAndRecord(ctx context.Context, command *emailCommand) (*EmailChangeResult, error) {
	session := &audit.Write{Category: audit.CategoryEmailChange, Action: "session_invalidation",
		SubjectID:     command.entry.SubjectID,
		InitiatorRole: command.entry.InitiatorRole, CorrelationID: command.entry.CorrelationID,
		Outcome: audit.OutcomeCompleted, Payload: json.RawMessage(`{"reason_detail":"sessions_invalidated"}`)}
	if err := s.invalidateSessions(ctx, command.identityID); err != nil {
		session.Outcome = audit.OutcomeFailed
		session.Payload = json.RawMessage(`{"reason_detail":"session_invalidation_failed"}`)
	}
	record := context.WithoutCancel(ctx)
	if err := s.Audit.Append(record, session); err != nil {
		return nil, err
	}
	return &command.result, nil
}

func emailChangeIdentity(ctx context.Context, tx IdentityProjectionTx) (uuid.UUID, error) {
	allowed, err := tx.Credentials().HasPrivilege(ctx, VerdictActor(ctx), entity.PlatformID, "PLATFORM_USERS_ADMIN")
	if err != nil {
		return uuid.Nil, err
	}
	if !allowed {
		return uuid.Nil, domain.ErrForbidden
	}
	return tx.IdentityID(ctx)
}

func (s *EmailChangeService) confirmAndObserve(ctx context.Context, c *emailCommand, current *identity.Identity) (*identity.Identity, error) {
	if held := current.Email; held != c.details.NewEmail || !current.EmailVerified { // an address the provider holds unverified is written again
		current, c.failure = s.Identities.ChangeEmail(ctx, c.identityID, held, c.details.NewEmail)
		if c.failure != nil {
			current, c.failure = s.settle(ctx, c.identityID, held, c.details.NewEmail, c.failure)
		}
	}
	if c.failure != nil {
		c.entry.Outcome, c.details.OutcomeDetail = audit.OutcomeFailed, "provider_write_failed"
		if errors.Is(c.failure, identity.ErrEmailUnverified) {
			c.details.OutcomeDetail = "provider_address_unverified" // the provider holds the new address, unverified, and a retry writes it again
		}
		if errors.Is(c.failure, errEmailPending) {
			c.result.Pending, c.failure = true, nil
			c.entry.Outcome, c.details.OutcomeDetail = audit.OutcomePending, "provider_outcome_unknown"
		}
		var err error
		c.entry.Payload, err = json.Marshal(c.details)
		return nil, err
	}
	if current == nil || current.Email != c.details.NewEmail || !current.EmailVerified {
		return nil, fmt.Errorf("identity result unconfirmed: %w", domain.ErrConflict)
	}
	c.result.Email = current.Email
	return s.Identities.Identity(ctx, c.identityID)
}

func (s *EmailChangeService) projectionFailure(ctx context.Context, c *emailCommand, err error) (*EmailChangeResult, error) {
	c.entry.Outcome = audit.OutcomeFailed
	if c.result.Pending || c.result.Email != "" {
		c.entry.Outcome, c.result.Pending = audit.OutcomePending, true
		c.details.OutcomeDetail = "projection_refresh_uncertain"
	} else if c.details.OutcomeDetail == "" {
		c.details.OutcomeDetail = "projection_refresh_uncertain"
	}
	payload, encodeErr := json.Marshal(c.details)
	if encodeErr != nil {
		return nil, errors.Join(err, encodeErr)
	}
	c.entry.Payload = payload
	record := context.WithoutCancel(ctx)
	if auditErr := s.Repository.WithIdentityWrite(record, *c.entry.SubjectID, func(ctx context.Context, tx IdentityProjectionTx) error {
		return appendEmailOutcome(ctx, tx, c)
	}); auditErr != nil {
		return nil, errors.Join(err, auditErr)
	}
	if c.result.Pending {
		return &c.result, nil
	}
	return nil, err
}

var errEmailPending = errors.New("identity email outcome pending")

func (s *EmailChangeService) settle(ctx context.Context, id uuid.UUID, expected, desired string, writeErr error) (*identity.Identity, error) {
	observed, err := s.Identities.Identity(ctx, id)
	if err == nil && observed != nil && observed.Email == desired && observed.EmailVerified {
		return observed, nil
	}
	if errors.Is(writeErr, domain.ErrConflict) || errors.Is(writeErr, domain.ErrNotFound) || errors.Is(writeErr, domain.ErrInvalid) {
		return observed, writeErr
	}
	if err == nil && observed != nil && observed.Email != expected {
		return nil, fmt.Errorf("identity changed during command: %w", domain.ErrConflict)
	}
	return nil, errEmailPending
}

// Legacy user.email.change.retry.util.ts:36-38 pins three attempts and these gaps.
func (s *EmailChangeService) invalidateSessions(ctx context.Context, id uuid.UUID) error {
	call, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var err error
	for attempt := range 3 {
		if call.Err() != nil {
			return call.Err()
		}
		if err = s.Identities.InvalidateSessions(call, id); err == nil {
			return nil
		}
		if attempt == 2 {
			break
		}
		delay := []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}[attempt]
		timer := time.NewTimer(time.Duration(float64(delay) * (0.8 + rand.Float64()*0.4))) //nolint:gosec // retry jitter is not a security token
		select {
		case <-call.Done():
			timer.Stop()
			return call.Err()
		case <-timer.C:
		}
	}
	return err
}
