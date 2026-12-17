// Package hydra implements the app.HydraAdmin port against ORY Hydra's admin API (v26.2.0 payloads, measured by
// the same-Hydra probe d4-hydra-probe.md). Hand-rolled like adapter/kratos: a handful of endpoints.
package hydra

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type Client struct {
	baseURL   string
	publicURL string
	http      *http.Client
}

// NewClient talks to Hydra's admin API and, for discovery only, its public issuer.
func NewClient(adminBaseURL, publicBaseURL string) *Client {
	return &Client{baseURL: strings.TrimRight(adminBaseURL, "/"), publicURL: strings.TrimRight(publicBaseURL, "/"),
		http: &http.Client{Timeout: 10 * time.Second}}
}

// do sends one admin call; 404/410 (unknown or already handled challenge, unknown client) map to
// domain.ErrNotFound, 409 to domain.ErrConflict. A login or consent challenge the provider no longer has is also
// app.ErrChallengeGone (goneChallenge). Any other non-2xx is an error.
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	_, err := c.send(ctx, method, path, in, out)
	return err
}

// send is do that also returns the response headers (list pagination).
func (c *Client) send(ctx context.Context, method, path string, in, out any) (http.Header, error) {
	var body *bytes.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, fmt.Errorf("hydra %s %s: encode: %w", method, path, err)
		}
		body = bytes.NewReader(raw)
	} else {
		body = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, fmt.Errorf("hydra %s %s: %w", method, path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("hydra %s %s: %w", method, path, err)
	}
	defer resp.Body.Close() //nolint:errcheck // read-only body
	switch {
	case goneChallenge(path, resp):
		return nil, fmt.Errorf("hydra %s %s: %w: %w", method, path, app.ErrChallengeGone, domain.ErrNotFound)
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return nil, statusError{method: method, path: path, status: resp.StatusCode, cause: domain.ErrNotFound}
	case resp.StatusCode == http.StatusConflict:
		return nil, statusError{method: method, path: path, status: resp.StatusCode, cause: domain.ErrConflict}
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return nil, statusError{method: method, path: path, status: resp.StatusCode}
	}
	if out == nil {
		return resp.Header, nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return nil, fmt.Errorf("hydra %s %s: decode: %w", method, path, err)
	}
	return resp.Header, nil
}

// statusError is a non-2xx admin answer, wrapping domain.ErrNotFound or domain.ErrConflict where do maps one; a support
// reset's failure audit names its status (http_<code>).
type statusError struct {
	method, path string
	status       int
	cause        error
}

func (e statusError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("hydra %s %s: %v", e.method, e.path, e.cause)
	}
	return fmt.Sprintf("hydra %s %s: unexpected status %d", e.method, e.path, e.status)
}
func (e statusError) Unwrap() error   { return e.cause }
func (e statusError) HTTPStatus() int { return e.status }

const challengeRequests = "/admin/oauth2/auth/requests/"

// goneChallenge reports a login or consent challenge the provider no longer has: unknown (404), already handled (410),
// or older than ttl.login_consent_request, 30 minutes by default, which Hydra answers 401 with error
// request_unauthorized on get, accept and reject alike (measured on v26.2.0). Logout challenges are not classified,
// and any other 401 stays an error.
func goneChallenge(path string, resp *http.Response) bool {
	flow, ok := strings.CutPrefix(path, challengeRequests)
	if !ok || !strings.HasPrefix(flow, "login") && !strings.HasPrefix(flow, "consent") {
		return false
	}
	var refusal struct {
		Error string `json:"error"`
	}
	return resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone ||
		resp.StatusCode == http.StatusUnauthorized &&
			json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&refusal) == nil && refusal.Error == "request_unauthorized"
}

func challengePath(flow, action, param, challenge string) string {
	p := challengeRequests + flow
	if action != "" {
		p += "/" + action
	}
	return p + "?" + param + "=" + url.QueryEscape(challenge)
}

type redirect struct {
	RedirectTo string `json:"redirect_to"`
}

func (c *Client) put(ctx context.Context, path string, in any) (string, error) {
	var r redirect
	if err := c.do(ctx, http.MethodPut, path, in, &r); err != nil {
		return "", err
	}
	return r.RedirectTo, nil
}

func (c *Client) LoginRequest(ctx context.Context, challenge string) (*app.HydraLoginRequest, error) {
	var wire struct {
		Skip    bool            `json:"skip"`
		Subject string          `json:"subject"`
		Client  app.HydraClient `json:"client"`
	}
	if err := c.do(ctx, http.MethodGet, challengePath("login", "", "login_challenge", challenge), nil, &wire); err != nil {
		return nil, err
	}
	r := &app.HydraLoginRequest{Skip: wire.Skip, Client: wire.Client}
	if wire.Subject != "" {
		id, err := uuid.Parse(wire.Subject)
		if err != nil {
			return nil, fmt.Errorf("hydra login subject: %w", domain.ErrNotFound)
		}
		r.Subject = &id
	}
	return r, nil
}

func (c *Client) AcceptLogin(ctx context.Context, challenge string, a app.HydraLoginAccept) (string, error) {
	return c.put(ctx, challengePath("login", "accept", "login_challenge", challenge), a)
}

func (c *Client) RejectLogin(ctx context.Context, challenge string, r app.HydraReject) (string, error) {
	return c.put(ctx, challengePath("login", "reject", "login_challenge", challenge), r)
}

func (c *Client) ConsentRequest(ctx context.Context, challenge string) (*app.HydraConsentRequest, error) {
	var r app.HydraConsentRequest
	wire := struct {
		Subject json.RawMessage `json:"subject"`
		*app.HydraConsentRequest
	}{HydraConsentRequest: &r}
	if err := c.do(ctx, http.MethodGet, challengePath("consent", "", "consent_challenge", challenge), nil, &wire); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(wire.Subject, &r.Subject); err != nil {
		return nil, fmt.Errorf("hydra consent subject: %w: %w", domain.ErrNotFound, err)
	}
	return &r, nil
}

func (c *Client) AcceptConsent(ctx context.Context, challenge string, a app.HydraConsentAccept) (string, error) {
	return c.put(ctx, challengePath("consent", "accept", "consent_challenge", challenge), a)
}

func (c *Client) RejectConsent(ctx context.Context, challenge string, r app.HydraReject) (string, error) {
	return c.put(ctx, challengePath("consent", "reject", "consent_challenge", challenge), r)
}

func (c *Client) AcceptLogout(ctx context.Context, challenge string) (string, error) {
	if err := c.do(ctx, http.MethodGet, challengePath("logout", "", "logout_challenge", challenge), nil, nil); err != nil {
		return "", err
	}
	return c.put(ctx, challengePath("logout", "accept", "logout_challenge", challenge), nil)
}

func (c *Client) Client(ctx context.Context, id string) (*app.HydraClient, error) {
	var hc app.HydraClient
	return &hc, c.do(ctx, http.MethodGet, "/admin/clients/"+url.PathEscape(id), nil, &hc)
}

func (c *Client) CreateClient(ctx context.Context, in *app.HydraClient) (*app.HydraClient, error) {
	var hc app.HydraClient
	return &hc, c.do(ctx, http.MethodPost, "/admin/clients", in, &hc)
}

// Introspect asks the admin API whether a token is live (a revoked JWT still verifies offline, probe §7).
func (c *Client) Introspect(ctx context.Context, token string) (*app.HydraIntrospection, error) {
	var in app.HydraIntrospection
	if err := c.form(ctx, c.baseURL+"/admin/oauth2/introspect", url.Values{"token": {token}}, &in); err != nil {
		return nil, fmt.Errorf("hydra introspect: %w", err)
	}
	return &in, nil
}

// DeleteConsentSession ends one grant family by its consent request id ALONE (v26.2.0 refuses it combined with
// subject or client: 400). The delete is unscoped, and unknown or repeated ids also answer 204, so it proves nothing
// by itself.
func (c *Client) DeleteConsentSession(ctx context.Context, consentRequestID uuid.UUID) error {
	return c.do(ctx, http.MethodDelete, "/admin/oauth2/auth/sessions/consent?consent_request_id="+consentRequestParam(consentRequestID), nil, nil)
}

func (c *Client) DeleteLoginSessions(ctx context.Context, subject uuid.UUID) error {
	return c.do(ctx, http.MethodDelete, "/admin/oauth2/auth/sessions/login?subject="+url.QueryEscape(subject.String()), nil, nil)
}

// consentRequestParam is the one encoding of a consent request id toward Hydra: 32 hex characters. Hydra accepts the
// dashed form and deletes nothing with it (evidence 6f2d1776 run4); reading, uuid.UUID parses both forms.
func consentRequestParam(id uuid.UUID) string { return hex.EncodeToString(id[:]) }

// maxConsentSessionPages bounds one walk: at Hydra's default 100 per page it is 100,000 sessions, far beyond any
// subject's devices, so a longer walk is a paging loop and fails rather than confirming.
const maxConsentSessionPages = 1000

// ConsentSessions lists the consent request ids of a subject's grants across every page (default page size 100,
// Link rel="next" absent on the last page: evidence 6f2d1776 run5). A Link it cannot parse, a page seen twice or a
// walk past the bound is an error: a revocation is never confirmed from a partial list.
func (c *Client) ConsentSessions(ctx context.Context, subject uuid.UUID) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	seen := map[string]bool{}
	for path := "/admin/oauth2/auth/sessions/consent?subject=" + url.QueryEscape(subject.String()); path != ""; {
		if seen[path] || len(seen) == maxConsentSessionPages {
			return nil, fmt.Errorf("hydra consent sessions: paging does not terminate at %q", path)
		}
		seen[path] = true
		var page []struct {
			ConsentRequest struct {
				ID uuid.UUID `json:"consent_request_id"`
			} `json:"consent_request"`
		}
		header, err := c.send(ctx, http.MethodGet, path, nil, &page)
		if err != nil {
			return nil, err
		}
		for _, session := range page {
			ids = append(ids, session.ConsentRequest.ID)
		}
		if path, err = nextPage(header.Values("Link")); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// nextPage returns the admin-relative target of the rel="next" link, or "" on the last page.
func nextPage(headers []string) (string, error) {
	path, err := linkTarget(headers, "next")
	if err != nil {
		return "", fmt.Errorf("hydra consent sessions: %w", err)
	}
	if path != "" && !strings.HasPrefix(path, "/admin/") {
		return "", fmt.Errorf("hydra consent sessions: unexpected next link %q", path)
	}
	return path, nil
}

var errMalformedLink = errors.New("malformed Link header")

// linkTarget finds the first link whose relation types include rel, per RFC 8288: comma-separated link-values
// "<target>" followed by ";"-parameters whose values are tokens or quoted strings, rel holding space-separated,
// case-insensitive relation types. A header that does not parse is errMalformedLink.
func linkTarget(headers []string, rel string) (string, error) {
	for _, h := range headers {
		for rest := strings.TrimLeft(h, " \t,"); rest != ""; rest = strings.TrimLeft(rest, " \t,") {
			target, rels, tail, err := linkValue(rest)
			if err != nil {
				return "", err
			}
			if slices.ContainsFunc(rels, func(r string) bool { return strings.EqualFold(r, rel) }) {
				return target, nil
			}
			rest = tail
		}
	}
	return "", nil
}

// linkValue parses one link-value at the start of s and returns its target, its relation types and the remainder.
func linkValue(s string) (string, []string, string, error) {
	end := strings.IndexByte(s, '>')
	if !strings.HasPrefix(s, "<") || end < 0 {
		return "", nil, "", errMalformedLink
	}
	target, s := s[1:end], s[end+1:]
	var rels []string
	for s = strings.TrimLeft(s, " \t"); s != "" && s[0] != ','; s = strings.TrimLeft(s, " \t") {
		if s[0] != ';' {
			return "", nil, "", errMalformedLink
		}
		name, value, rest, err := linkParam(strings.TrimLeft(s[1:], " \t"))
		if err != nil {
			return "", nil, "", err
		}
		if strings.EqualFold(name, "rel") {
			rels = strings.Fields(value)
		}
		s = rest
	}
	return target, rels, s, nil
}

// linkParam parses one "name[=value]" parameter, the value a token or a quoted string.
func linkParam(s string) (string, string, string, error) {
	n := strings.IndexAny(s, "=;, \t")
	if n < 0 {
		n = len(s)
	}
	name, s := s[:n], strings.TrimLeft(s[n:], " \t")
	if name == "" {
		return "", "", "", errMalformedLink
	}
	if !strings.HasPrefix(s, "=") {
		return name, "", s, nil
	}
	s = strings.TrimLeft(s[1:], " \t")
	if !strings.HasPrefix(s, `"`) {
		n = strings.IndexAny(s, ";, \t")
		if n < 0 {
			n = len(s)
		}
		return name, s[:n], s[n:], nil
	}
	var value strings.Builder
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if i++; i == len(s) {
				return "", "", "", errMalformedLink
			}
			value.WriteByte(s[i])
		case '"':
			return name, value.String(), s[i+1:], nil
		default:
			value.WriteByte(s[i])
		}
	}
	return "", "", "", errMalformedLink
}

func (c *Client) form(ctx context.Context, endpoint string, values url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(values.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close() //nolint:errcheck // read-only body
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Discovery reads the issuer's own published metadata (/.well-known/openid-configuration on the public issuer).
func (c *Client) Discovery(ctx context.Context) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.publicURL+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("hydra discovery: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // read-only body
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("hydra discovery: unexpected status %d", resp.StatusCode)
	}
	var doc map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return nil, fmt.Errorf("hydra discovery: %w", err)
	}
	return doc, nil
}
