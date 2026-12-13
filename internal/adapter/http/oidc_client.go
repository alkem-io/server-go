package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"
	"golang.org/x/oauth2"

	"github.com/alkem-io/server-go/internal/config"
)

// oidcClient is the relying-party half of the BFF: discovery,
// PKCE code flow, id-token verification, refresh, end-session.
type oidcClient struct {
	oauth             oauth2.Config
	verifier          *oidc.IDTokenVerifier
	httpClient        *http.Client
	endSession        *url.URL
	revocation        string
	postLogoutDefault string
}

func newOIDCClient(ctx context.Context, cfg config.OIDC) (*oidcClient, error) {
	httpClient := &http.Client{Timeout: cfg.HTTPTimeout}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, httpClient)
	provider, err := oidc.NewProvider(ctx, cfg.IssuerURL)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery %s: %w", cfg.IssuerURL, err)
	}
	var meta struct {
		EndSessionEndpoint string `json:"end_session_endpoint"`
		RevocationEndpoint string `json:"revocation_endpoint"`
	}
	if err := provider.Claims(&meta); err != nil || meta.EndSessionEndpoint == "" {
		return nil, fmt.Errorf("issuer %s exposes no end_session_endpoint", cfg.IssuerURL)
	}
	issuer, err := url.Parse(cfg.IssuerURL)
	if err != nil || issuer.Host == "" {
		return nil, errors.New("invalid OIDC issuer URL")
	}
	endSession := oidcRedirectTarget(meta.EndSessionEndpoint, issuer.Host)
	if endSession == nil {
		return nil, errors.New("invalid OIDC end_session_endpoint")
	}
	if meta.RevocationEndpoint == "" {
		return nil, fmt.Errorf("issuer %s exposes no revocation_endpoint", cfg.IssuerURL)
	}
	pld, err := postLogoutDefault(cfg.RedirectURI)
	if err != nil {
		return nil, err
	}
	return &oidcClient{
		oauth: oauth2.Config{
			ClientID:    cfg.ClientID,
			RedirectURL: cfg.RedirectURI,
			Endpoint:    provider.Endpoint(),
			Scopes:      []string{oidc.ScopeOpenID, "profile", "email", oidc.ScopeOfflineAccess, "alkemio"},
		},
		verifier:          provider.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
		httpClient:        httpClient,
		endSession:        endSession,
		revocation:        meta.RevocationEndpoint,
		postLogoutDefault: pld,
	}, nil
}

// postLogoutDefault is DERIVED, not configured (contract §5, upstream
// parity): origin of the redirect URI + /logout — equal by construction to
// the value registered in the client's post_logout_redirect_uris.
func postLogoutDefault(redirectURI string) (string, error) {
	u, err := url.Parse(redirectURI)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("OIDC_WEB_REDIRECT_URI %q is not an absolute URL", redirectURI)
	}
	return u.Scheme + "://" + u.Host + "/logout", nil
}

// authURL builds the upstream-parity authorization redirect (contract §1).
func (c *oidcClient) authURL(state, nonce, verifier string) string {
	return c.oauth.AuthCodeURL(state,
		oauth2.S256ChallengeOption(verifier),
		oauth2.SetAuthURLParam("nonce", nonce),
		oauth2.SetAuthURLParam("audience", "alkemio-web"),
		oauth2.SetAuthURLParam("prompt", "login"),
	)
}

// idTokenClaims are what the session needs from a verified id_token.
type idTokenClaims struct {
	Email           string    `json:"email"`
	EmailVerified   bool      `json:"email_verified"`
	AMR             []string  `json:"amr"`
	Sub             uuid.UUID `json:"sub"`
	Nonce           string    `json:"nonce"`
	ActorID         uuid.UUID `json:"alkemio_actor_id"`
	AuthenticatedAt int64     `json:"alkemio_authenticated_at"`
	ACR             string    `json:"acr"`
	rawToken        string
}

// exchange runs the code→token exchange (PKCE verifier) and verifies the
// id_token including the NONCE (contract §2).
func (c *oidcClient) exchange(ctx context.Context, code, verifier, nonce string) (*oauth2.Token, *idTokenClaims, error) {
	token, err := c.oauth.Exchange(c.httpContext(ctx), code, oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, nil, fmt.Errorf("code exchange: %w", err)
	}
	claims, err := c.verifyIDToken(ctx, token, nonce)
	if err != nil {
		return nil, nil, err
	}
	return token, claims, nil
}

var errIDTokenNonceMismatch = errors.New("id_token nonce mismatch")

func (c *oidcClient) verifyIDToken(ctx context.Context, token *oauth2.Token, nonce string) (*idTokenClaims, error) {
	claims, err := c.verifiedIDClaims(ctx, token)
	if err != nil {
		return nil, err
	}
	if nonce == "" || claims.Nonce != nonce {
		return nil, errIDTokenNonceMismatch
	}
	return claims, nil
}

func (c *oidcClient) verifiedIDClaims(ctx context.Context, token *oauth2.Token) (*idTokenClaims, error) {
	raw, _ := token.Extra("id_token").(string)
	if raw == "" {
		return nil, errors.New("token response carries no id_token")
	}
	idt, err := c.verifier.Verify(ctx, raw)
	if err != nil {
		return nil, fmt.Errorf("id_token verify: %w", err)
	}
	claims := &idTokenClaims{rawToken: raw}
	if err := idt.Claims(claims); err != nil {
		return nil, fmt.Errorf("id_token claims: %w", err)
	}
	if claims.Sub == uuid.Nil {
		return nil, errors.New("id_token missing subject")
	}
	return claims, nil
}

func (c *oidcClient) refreshIdentity(ctx context.Context, token *oauth2.Token, subject uuid.UUID) (*idTokenClaims, error) {
	if token.Extra("id_token") == nil {
		return nil, nil
	}
	claims, err := c.verifiedIDClaims(ctx, token)
	if err != nil {
		return nil, err
	}
	if claims.Sub != subject {
		return nil, errors.New("id_token subject mismatch")
	}
	return claims, nil
}

// refresh rotates the token set. The injected expired token forces an
// immediate refresh-token grant.
func (c *oidcClient) refresh(ctx context.Context, refreshToken string) (*oauth2.Token, error) {
	return c.oauth.TokenSource(c.httpContext(ctx), &oauth2.Token{RefreshToken: refreshToken}).Token()
}

func (c *oidcClient) httpContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, c.httpClient)
}

// revokeRefreshToken asks the issuer to revoke a refresh token and the grant behind it (RFC 7009; the client is public,
// so it authenticates by client_id alone). Callers that cannot let a failure change their outcome log it.
func (c *oidcClient) revokeRefreshToken(ctx context.Context, refreshToken string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.httpClient.Timeout)
	defer cancel()
	form := url.Values{"token": {refreshToken}, "token_type_hint": {"refresh_token"}, "client_id": {c.oauth.ClientID}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.revocation, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("revocation request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.httpClient.Do(req) //nolint:gosec // the endpoint comes from the issuer's discovery document
	if err != nil {
		return fmt.Errorf("revocation: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("revocation: issuer answered %d", resp.StatusCode)
	}
	return nil
}

// endSessionURL builds the Hydra logout redirect (contract §5). Hydra
// validates post_logout_redirect_uri against the client registration.
func (c *oidcClient) endSessionURL(params url.Values) string {
	target := *c.endSession
	query := target.Query()
	for key, values := range params {
		query[key] = values
	}
	target.RawQuery = query.Encode()
	return target.String()
}

// classifyRefreshError returns (errorCode, terminal): the
// transient set is exactly temporarily_unavailable + transport-level/5xx
// failures; every other OAuth code — known or unknown — tears the session
// down (upstream default-deny).
func classifyRefreshError(err error) (string, bool) {
	var rerr *oauth2.RetrieveError
	if !errors.As(err, &rerr) {
		return "network_error", false
	}
	code := rerr.ErrorCode
	if code == "" {
		var body struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(rerr.Body, &body)
		code = body.Error
	}
	switch {
	case code == "temporarily_unavailable":
		return code, false
	case code == "" && rerr.Response != nil && rerr.Response.StatusCode >= 500:
		return "upstream_error", false
	case code == "":
		return "unknown_error", false
	default:
		return code, code == "invalid_grant"
	}
}
