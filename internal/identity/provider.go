// Package identity defines the identity-provider ports (Kratos admin lookup;
// live browser session) and their shared account metadata.
package identity

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// Identity carries the traits identity-resolve provisioning reads
// (upstream identity.schema.json: email required, names minLength 1).
type Identity struct {
	ID                          uuid.UUID
	Email                       string
	Terms                       *bool // nil when the provider did not report a recognized value
	State                       string
	UpdatedAt                   time.Time
	PasswordCredentialUpdatedAt *time.Time
	CredentialTypes             []string
	SecondFactors               []string // "<type>:<time it was set up>" per second factor, so a replaced factor reads as changed
	OIDCProviders               []string
	EmailVerified               bool
	FirstName                   string
	LastName                    string
	DisplayName                 string
	Traits                      map[string]any // Kratos profile traits for legacy OAuth claims
}

// Provider resolves a Kratos identity id to its traits. Unknown ids map to
// domain.ErrNotFound (resolve answers 404, creates nothing).
type Provider interface {
	Identity(ctx context.Context, id uuid.UUID) (*Identity, error)
}

// SecondFactorCredential is a Kratos type removed in a support reset.
type SecondFactorCredential string

const (
	SecondFactorTOTP     SecondFactorCredential = "totp"
	SecondFactorWebAuthn SecondFactorCredential = "webauthn"
	SecondFactorRecovery SecondFactorCredential = "lookup_secret"
)

// Stamp is a second factor of this type as the capture compares it, "<type>:<time it was set up>", so a replaced factor
// reads as changed.
func (c SecondFactorCredential) Stamp(at time.Time) string {
	return string(c) + ":" + at.UTC().Format(time.RFC3339Nano)
}

// WebAuthnKey is one key's metadata in a Kratos WebAuthn credential's configuration; Core reads no key material.
type WebAuthnKey struct {
	Passwordless bool      `json:"is_passwordless"`
	AddedAt      time.Time `json:"added_at"`
}

// WebAuthnSecondFactors lists when each key that is not passwordless was added: Kratos also keeps a key-less WebAuthn
// entry for the identity schema's e-mail identifier (deploy/dev/kratos/identity.schema.json), which is no second factor.
func WebAuthnSecondFactors(keys []WebAuthnKey) []time.Time {
	var added []time.Time
	for _, key := range keys {
		if !key.Passwordless {
			added = append(added, key.AddedAt)
		}
	}
	return added
}

// Session is a live browser session at the identity provider: who, and how they actually authenticated.
type Session struct {
	IdentityID      uuid.UUID
	AuthenticatedAt time.Time
	Assurance       string
	Methods         []string // e.g. "password", in authentication order
	Email           string   // the identity's address trait and whether it is verified, as of this session read
	EmailVerified   bool
}

// ErrEmailUnverified is an address change after which the provider holds the new address unverified.
var ErrEmailUnverified = errors.New("provider left the new email address unverified")

// ErrSecondFactorOwed is a live session that still owes its second step; a login redirect must ask for it or it loops.
var ErrSecondFactorOwed = errors.New("session owes its second factor")

// Sessions resolves the browser's identity-provider session cookies. No live session maps to
// domain.ErrNotFound; a session that owes its second step maps to an error wrapping both ErrSecondFactorOwed and
// domain.ErrNotFound.
type Sessions interface {
	Session(ctx context.Context, cookieHeader string) (*Session, error)
}

// Page carries opaque provider pagination; bootstrap only needs identity keys.
type Page struct {
	IDs  []uuid.UUID
	Next string
}

// ProviderIdentity is one identity of the provider's admin listing (legacy
// S:platform-admin/core/identity/dto/kratos.identity.dto.ts:9-45).
type ProviderIdentity struct {
	ID                  uuid.UUID
	Email               string
	FirstName, LastName *string
	CreatedAt           time.Time
	VerificationStatus  string
	IsVerified          bool
}
