// Package kratos implements the identity.Provider and identity.Sessions ports
// against the Kratos admin and public APIs.
// Two endpoints — hand-rolled client, the Ory SDK's generated surface is not
// worth the dependency.
package kratos

import (
	"bytes"
	"cmp"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/identity"
)

type Client struct {
	baseURL   string
	publicURL string
	providers []string
	http      *http.Client
	Logger    *zap.Logger
}

func NewClient(adminBaseURL, publicBaseURL string, providers ...string) *Client {
	return &Client{
		baseURL:   strings.TrimRight(adminBaseURL, "/"),
		publicURL: strings.TrimRight(publicBaseURL, "/"),
		providers: providers,
		http:      &http.Client{Timeout: 10 * time.Second},
		Logger:    zap.NewNop(),
	}
}

func (c *Client) admin(ctx context.Context, method, path string, body []byte) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/admin/identities"+path, bytes.NewReader(body))
	if err != nil {
		return nil, nil, fmt.Errorf("kratos admin request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("kratos admin: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // read-only body
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var cause error
		switch resp.StatusCode {
		case http.StatusNotFound:
			cause = domain.ErrNotFound
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
			cause = domain.ErrInvalid
		case http.StatusConflict:
			cause = domain.ErrConflict
		}
		return nil, nil, adminStatusError{status: resp.StatusCode, cause: cause}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, nil, fmt.Errorf("kratos admin response: %w", err)
	}
	return raw, resp.Header, nil
}

func (c *Client) AvatarPicture(ctx context.Context, id uuid.UUID, limit int64) ([]byte, error) {
	raw, _, err := c.admin(ctx, http.MethodGet, "/"+id.String(), nil)
	var row kratosIdentity
	if err != nil || json.Unmarshal(raw, &row) != nil || row.ID != id {
		return nil, domain.ErrUnavailable
	}
	if uri := strings.TrimSpace(row.Traits.Picture); uri != "" {
		return fetchAvatarPicture(ctx, avatarPictureClient(), uri, limit)
	}
	return nil, nil
}

func avatarPictureClient() *http.Client {
	dialer := net.Dialer{Control: publicAvatarAddress}
	return &http.Client{Transport: &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true}, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func fetchAvatarPicture(ctx context.Context, client *http.Client, uri string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil || req.URL.Scheme != "https" || req.URL.Hostname() == "" || req.URL.User != nil || limit <= 0 {
		return nil, domain.ErrInvalid
	}
	resp, err := client.Do(req) //nolint:gosec // HTTPS only, direct public IP dial, no redirects or ambient credentials.
	if err != nil {
		return nil, domain.ErrUnavailable
	}
	defer resp.Body.Close() //nolint:errcheck // read-only body
	if resp.StatusCode != http.StatusOK {
		return nil, domain.ErrUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) == 0 || int64(len(body)) > limit {
		return nil, domain.ErrInvalid
	}
	return body, nil
}

// Control sees the resolved peer before the dial, including when DNS returned a private address.
func publicAvatarAddress(_, address string, _ syscall.RawConn) error {
	endpoint, err := netip.ParseAddrPort(address)
	ip := endpoint.Addr().Unmap()
	nonPublic := ip.Is4() && (ip.As4()[0] == 0 || ip.As4()[0] >= 240 || netip.MustParsePrefix("100.64.0.0/10").Contains(ip))
	if err != nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || nonPublic {
		return domain.ErrInvalid
	}
	return nil
}

type adminStatusError struct {
	status int
	cause  error
}

func (e adminStatusError) Error() string   { return fmt.Sprintf("kratos admin status %d", e.status) }
func (e adminStatusError) Unwrap() error   { return e.cause }
func (e adminStatusError) HTTPStatus() int { return e.status }

func (c *Client) Identity(ctx context.Context, id uuid.UUID) (*identity.Identity, error) {
	// The WebAuthn key metadata tells an enrolled key from the key-less entry Kratos keeps for the e-mail identifier.
	raw, _, err := c.admin(ctx, http.MethodGet, "/"+id.String()+"?include_credential=webauthn", nil)
	if err != nil {
		return nil, fmt.Errorf("kratos identity %s: %w", id, err)
	}
	var body kratosIdentity
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("kratos identity %s: decode: %w", id, err)
	}
	if body.ID != id {
		return nil, fmt.Errorf("kratos identity mismatch: %w", domain.ErrInvalid)
	}
	var profile struct {
		Traits map[string]any `json:"traits"`
	}
	if err := json.Unmarshal(raw, &profile); err != nil {
		return nil, fmt.Errorf("kratos identity %s: decode traits: %w", id, err)
	}
	result := body.toIdentity(c.providers)
	result.Traits = profile.Traits
	return result, nil
}

func (c *Client) DeleteIdentity(ctx context.Context, id uuid.UUID) error {
	_, _, err := c.admin(ctx, http.MethodDelete, "/"+id.String(), nil)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	return err
}

func (c *Client) Identities(ctx context.Context, token string) (identity.Page, error) {
	rows, next, err := c.list(ctx, token, url.Values{})
	if err != nil {
		return identity.Page{}, err
	}
	page := identity.Page{IDs: make([]uuid.UUID, 0, len(rows)), Next: next}
	for _, row := range rows {
		page.IDs = append(page.IDs, row.ID)
	}
	return page, nil
}

const identityProviderPage = 250

// ListIdentities reads one provider page in the provider's order, each identity with legacy's admin fields: the first
// verifiable address's value, status and verification (S:platform-admin/core/identity/admin.identity.service.ts:164-187).
func (c *Client) ListIdentities(ctx context.Context, token string) ([]identity.ProviderIdentity, string, error) {
	rows, next, err := c.list(ctx, token, url.Values{"page_size": {strconv.Itoa(identityProviderPage)}})
	if err != nil {
		return nil, "", err
	}
	identities := make([]identity.ProviderIdentity, 0, len(rows))
	for _, row := range rows {
		p := identity.ProviderIdentity{ID: row.ID, Email: cmp.Or(row.Traits.Email, "Unknown"), CreatedAt: row.CreatedAt, VerificationStatus: "unknown"}
		if row.Traits.Name.First != "" {
			p.FirstName = &row.Traits.Name.First
		}
		if row.Traits.Name.Last != "" {
			p.LastName = &row.Traits.Name.Last
		}
		if len(row.VerifiableAddresses) > 0 {
			first := row.VerifiableAddresses[0]
			p.Email, p.VerificationStatus, p.IsVerified = cmp.Or(first.Value, p.Email), cmp.Or(first.Status, "unknown"), first.Verified
		}
		identities = append(identities, p)
	}
	return identities, next, nil
}

func (c *Client) list(ctx context.Context, token string, query url.Values) ([]kratosIdentity, string, error) {
	if token != "" {
		query.Set("page_token", token)
	}
	raw, headers, err := c.admin(ctx, http.MethodGet, "?"+query.Encode(), nil)
	if err != nil {
		return nil, "", err
	}
	var rows []kratosIdentity
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, "", fmt.Errorf("kratos identities: %w", err)
	}
	for _, row := range rows {
		if row.ID == uuid.Nil {
			return nil, "", errors.New("kratos identities: an identity without id")
		}
	}
	next := ""
	for _, link := range strings.Split(headers.Get("Link"), ",") {
		target, relation, ok := strings.Cut(strings.TrimSpace(link), ";")
		if !ok || strings.TrimSpace(relation) != `rel="next"` {
			continue
		}
		if !strings.HasPrefix(target, "<") || !strings.HasSuffix(target, ">") {
			return nil, "", errors.New("kratos identities: malformed next link")
		}
		parsed, err := url.Parse(strings.TrimSuffix(strings.TrimPrefix(target, "<"), ">"))
		if err != nil {
			return nil, "", fmt.Errorf("kratos next page: %w", err)
		}
		if next = parsed.Query().Get("page_token"); next == "" {
			return nil, "", errors.New("kratos identities: next link without token")
		}
	}
	return rows, next, nil
}

type kratosIdentity struct {
	ID          uuid.UUID `json:"id"`
	State       string    `json:"state"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	Credentials struct {
		Password *struct {
			UpdatedAt time.Time `json:"updated_at"`
		} `json:"password"`
		OIDC *struct {
			Identifiers []string `json:"identifiers"`
		} `json:"oidc"`
		Passkey *struct{} `json:"passkey"`
		// The second-factor methods, present without their secrets. WebAuthn is a second factor only, passkeys being
		// their own method (kratos.yml webauthn passwordless: false, as legacy's 29f3090c8 .build/ory/kratos/kratos.yml:71-75).
		TOTP     *kratosCredential `json:"totp"`
		WebAuthn *webauthnKeys     `json:"webauthn"`
		Recovery *kratosCredential `json:"lookup_secret"`
	} `json:"credentials"`
	Traits struct {
		Email       string `json:"email"`
		Picture     string `json:"picture"`
		DisplayName any    `json:"display_name"`
		Terms       any    `json:"accepted_terms"`
		Name        struct {
			First string `json:"first"`
			Last  string `json:"last"`
		} `json:"name"`
	} `json:"traits"`
	VerifiableAddresses []struct {
		Value    string `json:"value"`
		Status   string `json:"status"`
		Verified bool   `json:"verified"`
	} `json:"verifiable_addresses"`
}

// kratosCredential is a credential's metadata, read without its configuration.
type kratosCredential struct {
	CreatedAt time.Time `json:"created_at"`
}

// webauthnKeys is the WebAuthn key metadata include_credential=webauthn returns; Core reads no key material.
type webauthnKeys struct {
	Config struct {
		Credentials []struct {
			Passwordless bool      `json:"is_passwordless"`
			AddedAt      time.Time `json:"added_at"`
		} `json:"credentials"`
	} `json:"config"`
}

// secondFactors lists when each enrolled key that is not passwordless was added: Kratos also keeps a key-less WebAuthn
// entry for the identity schema's e-mail identifier (deploy/dev/kratos/identity.schema.json), which is no second factor.
func (w *webauthnKeys) secondFactors() []time.Time {
	if w == nil {
		return nil
	}
	var added []time.Time
	for _, key := range w.Config.Credentials {
		if !key.Passwordless {
			added = append(added, key.AddedAt)
		}
	}
	return added
}

func (k *kratosIdentity) toIdentity(providers []string) *identity.Identity {
	displayName, _ := k.Traits.DisplayName.(string)
	idn := &identity.Identity{ID: k.ID, Email: k.Traits.Email, FirstName: k.Traits.Name.First, LastName: k.Traits.Name.Last,
		DisplayName: displayName, Terms: acceptedTerms(k.Traits.Terms), State: k.State, UpdatedAt: k.UpdatedAt}
	if k.Credentials.OIDC != nil {
		idn.CredentialTypes = append(idn.CredentialTypes, "oidc")
		idn.OIDCProviders = oidcProviderNames(k.Credentials.OIDC.Identifiers, providers)
	}
	if k.Credentials.Passkey != nil {
		idn.CredentialTypes = append(idn.CredentialTypes, "passkey")
	}
	if k.Credentials.Password != nil {
		idn.PasswordCredentialUpdatedAt = &k.Credentials.Password.UpdatedAt
		idn.CredentialTypes = append(idn.CredentialTypes, "password")
	}
	// Each second factor is stamped with when it was set up: Kratos writes a new credential when TOTP is enabled or the
	// recovery codes are regenerated, and keeps the creation time when a recovery code is used (totp/settings.go,
	// lookup/settings.go, lookup/login.go), so the stamps change exactly when the factors do.
	idn.SecondFactors = []string{}
	factor := func(kind identity.SecondFactorCredential, at time.Time) {
		if !slices.Contains(idn.CredentialTypes, string(kind)) {
			idn.CredentialTypes = append(idn.CredentialTypes, string(kind))
		}
		idn.SecondFactors = append(idn.SecondFactors, string(kind)+":"+at.UTC().Format(time.RFC3339Nano))
	}
	if k.Credentials.TOTP != nil {
		factor(identity.SecondFactorTOTP, k.Credentials.TOTP.CreatedAt)
	}
	for _, added := range k.Credentials.WebAuthn.secondFactors() {
		factor(identity.SecondFactorWebAuthn, added)
	}
	if k.Credentials.Recovery != nil {
		factor(identity.SecondFactorRecovery, k.Credentials.Recovery.CreatedAt)
	}
	for _, a := range k.VerifiableAddresses {
		if strings.EqualFold(a.Value, idn.Email) {
			idn.EmailVerified = a.Verified
		}
	}
	return idn
}

func acceptedTerms(value any) *bool {
	if v, ok := value.(bool); ok {
		return &v
	}
	v, _ := value.(string)
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "yes":
		return new(true)
	case "false", "0", "no":
		return new(false)
	default:
		return nil
	}
}

func oidcProviderNames(identifiers, known []string) []string {
	var providers []string
	for _, identifier := range identifiers {
		provider, subject, _ := strings.Cut(identifier, ":")
		if subject != "" && slices.Contains(known, provider) && !slices.Contains(providers, provider) {
			providers = append(providers, provider)
		}
	}
	slices.Sort(providers)
	return providers
}

// Session resolves the browser's Kratos session from its cookies (public /sessions/whoami): the identity
// and the methods it actually authenticated with. 401 = no live session; 403 with Kratos error id
// session_aal2_required = a session that owes its second step; any other 403 = no live session.
func (c *Client) Session(ctx context.Context, cookieHeader string) (*identity.Session, error) {
	if cookieHeader == "" {
		return nil, fmt.Errorf("kratos session: %w", domain.ErrNotFound)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.publicURL+"/sessions/whoami", nil)
	if err != nil {
		return nil, fmt.Errorf("kratos session request: %w", err)
	}
	req.Header.Set("Cookie", cookieHeader)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("kratos session: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // read-only body
	var refusal struct {
		Error struct {
			ID string `json:"id"`
		} `json:"error"`
	}
	switch {
	case resp.StatusCode == http.StatusForbidden && json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&refusal) == nil &&
		refusal.Error.ID == "session_aal2_required":
		return nil, fmt.Errorf("kratos session: %w: %w", identity.ErrSecondFactorOwed, domain.ErrNotFound)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("kratos session: %w", domain.ErrNotFound)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("kratos session: unexpected status %d", resp.StatusCode)
	}
	var body struct {
		Active          bool           `json:"active"`
		AuthenticatedAt time.Time      `json:"authenticated_at"`
		Assurance       string         `json:"authenticator_assurance_level"`
		Identity        kratosIdentity `json:"identity"`
		Methods         []struct {
			Method string `json:"method"`
		} `json:"authentication_methods"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("kratos session: decode: %w", err)
	}
	if !body.Active {
		return nil, fmt.Errorf("kratos session: inactive: %w", domain.ErrNotFound)
	}
	observed := body.Identity.toIdentity(nil)
	s := &identity.Session{IdentityID: body.Identity.ID, AuthenticatedAt: body.AuthenticatedAt, Assurance: body.Assurance,
		Email: observed.Email, EmailVerified: observed.EmailVerified}
	for _, m := range body.Methods {
		if m.Method != "" && !slices.Contains(s.Methods, m.Method) {
			s.Methods = append(s.Methods, m.Method)
		}
	}
	return s, nil
}

// SecondFactorWays requests WebAuthn public key metadata only. The other
// credential types are counted from their presence without fetching secrets.
func (c *Client) SecondFactorWays(ctx context.Context, id uuid.UUID) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw, _, err := c.admin(ctx, http.MethodGet, "/"+id.String()+"?include_credential=webauthn", nil)
	if err != nil {
		return 0, fmt.Errorf("kratos second-factor ways: %w", err)
	}
	var body struct {
		ID          uuid.UUID
		Credentials struct {
			TOTP     *kratosCredential `json:"totp"`
			Recovery *kratosCredential `json:"lookup_secret"`
			WebAuthn *webauthnKeys     `json:"webauthn"`
		}
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return 0, fmt.Errorf("kratos second-factor ways decode: %w", err)
	}
	if body.ID != id {
		return 0, fmt.Errorf("kratos second-factor identity mismatch: %w", domain.ErrUnavailable)
	}
	var count int
	for _, credential := range []*kratosCredential{body.Credentials.TOTP, body.Credentials.Recovery} {
		if credential != nil {
			count++
		}
	}
	return count + len(body.Credentials.WebAuthn.secondFactors()), nil
}

// CleverbaseSubject is the signer a Cleverbase journey must match for this identity, read at signing time (legacy
// kratos.service.ts:515-573): the subject of its cleverbase:<sub> identifier, or, when its stored initial id_token
// carries com.cleverbase.signing_certificate, that certificate's subject serialNumber; "" when it has none, or when the stored
// token or certificate is malformed.
func (c *Client) CleverbaseSubject(ctx context.Context, id uuid.UUID) (string, error) {
	raw, _, err := c.admin(ctx, http.MethodGet, "/"+id.String()+"?include_credential=oidc", nil)
	if err != nil {
		return "", fmt.Errorf("kratos identity %s: %w", id, err)
	}
	var body struct {
		Credentials struct {
			OIDC struct {
				Identifiers []string `json:"identifiers"`
				Config      struct {
					Providers []oidcProvider `json:"providers"`
				} `json:"config"`
			} `json:"oidc"`
		} `json:"credentials"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", fmt.Errorf("kratos identity %s: decode: %w", id, err)
	}
	oidc := body.Credentials.OIDC
	at := slices.IndexFunc(oidc.Identifiers, func(identifier string) bool { return strings.HasPrefix(identifier, "cleverbase:") })
	provider := slices.IndexFunc(oidc.Config.Providers, func(p oidcProvider) bool { return p.Provider == "cleverbase" })
	if at < 0 || oidc.Identifiers[at] == "cleverbase:" {
		return "", nil
	}
	subject := strings.TrimPrefix(oidc.Identifiers[at], "cleverbase:")
	if provider < 0 || oidc.Config.Providers[provider].InitialIDToken == nil {
		return subject, nil
	}
	signer, ok := certificateSerial(*oidc.Config.Providers[provider].InitialIDToken, subject)
	if !ok {
		c.Logger.Warn("Stored Cleverbase signing identity is unavailable", zap.Stringer("identity_id", id))
	}
	return signer, nil
}

type oidcProvider struct {
	Provider       string  `json:"provider"`
	InitialIDToken *string `json:"initial_id_token"`
}

// certificateSerial is legacy's reading of a stored initial id_token: a blank token keeps the provider subject; an unreadable
// token, a non-string claim or a certificate without a subject serialNumber give none; ok is false where legacy warned.
func certificateSerial(token, subject string) (string, bool) {
	if strings.TrimSpace(token) == "" {
		return subject, false
	}
	parts := strings.Split(token, ".")
	var claims map[string]any
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[min(1, len(parts)-1)], "="))
	if len(parts) != 3 || err != nil || json.Unmarshal(payload, &claims) != nil || claims == nil {
		return "", false
	}
	claim, present := claims["com.cleverbase.signing_certificate"]
	if !present {
		return subject, true
	}
	text, _ := claim.(string)
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		return "", false
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil || certificate.Subject.SerialNumber == "" {
		return "", false
	}
	return certificate.Subject.SerialNumber, true
}
