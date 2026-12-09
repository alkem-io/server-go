package http

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/oauth2"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

const (
	classicClient    = "element-classic-android"
	classicLoginPath = "/_matrix/client/v3/login"
	classicCallback  = classicLoginPath + "/sso/callback"
	classicApp       = "element://connect"
	classicCookie    = "alkemio_matrix_classic_sso"
)

type classicLogin struct {
	oidc         *oidcClient
	oauth        oauth2.Config
	provider     matrixclient.MatrixAuthenticator
	ids          matrixclient.MatrixIDs
	key          []byte
	devicePrefix string
	maxBody      int64
	secure       bool
}

func mountClassicLogin(ctx context.Context, r chi.Router, d Deps, oc *oidcClient, preAuthKey []byte) error {
	if d.Matrix.ServerName == "" || d.OIDCProvider == nil || d.OIDCProvider.Clients == nil {
		return nil
	}
	row, err := d.OIDCProvider.Clients.OIDCClient(ctx, classicClient)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load Classic Matrix client: %w", err)
	}
	if len(preAuthKey) < 32 || len(row.Client.RedirectURIs) != 1 || !slices.Contains(row.Client.GrantTypes, "authorization_code") ||
		row.Broker || row.Client.TokenEndpointAuthMethod != "none" || row.Consent.DevicePrefix == "" {
		return fmt.Errorf("invalid Classic Matrix client declaration: %w", domain.ErrInvalid)
	}
	redirect, err := url.Parse(row.Client.RedirectURIs[0])
	if err != nil || !validClassicCallback(redirect) {
		return fmt.Errorf("invalid Classic Matrix callback declaration: %w", domain.ErrInvalid)
	}
	endpoint := oc.oauth.Endpoint
	endpoint.AuthStyle = oauth2.AuthStyleInParams
	h := classicLogin{
		oidc: oc, provider: d.OIDCProvider, ids: matrixclient.MatrixIDs{Server: d.Matrix.ServerName},
		key: classicDigest(preAuthKey, "login-signing-key"), secure: redirect.Scheme == "https", maxBody: d.Matrix.MaxRequestBytes,
		oauth:        oauth2.Config{ClientID: classicClient, RedirectURL: redirect.String(), Endpoint: endpoint, Scopes: row.Consent.Scopes},
		devicePrefix: row.Consent.DevicePrefix,
	}
	r.Get(classicLoginPath, h.flows)
	r.Get(classicLoginPath+"/sso/redirect", h.redirect)
	r.Get(classicCallback, h.callback)
	r.Post(classicLoginPath, h.login)
	r.Options(classicLoginPath, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	return nil
}

func validClassicCallback(redirect *url.URL) bool {
	return redirect.Path == classicCallback && redirect.Host != "" &&
		(redirect.Scheme == "http" || redirect.Scheme == "https") && redirect.RawQuery == "" && redirect.Fragment == "" && redirect.User == nil
}

func (h classicLogin) flows(w http.ResponseWriter, _ *http.Request) {
	matrixclient.WriteJSON(w, http.StatusOK, map[string]any{"flows": []map[string]string{{"type": "m.login.sso"}, {"type": "m.login.token"}}})
}

func (h classicLogin) redirect(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if !slices.Equal(q["redirectUrl"], []string{classicApp}) || q.Get("action") == "register" {
		matrixclient.WriteError(w, matrixclient.InvalidParam("unsupported Classic application redirect"))
		return
	}
	state, err := randomHex()
	if err != nil {
		matrixclient.WriteError(w, err)
		return
	}
	value, err := h.sign(state, "browser", "", preAuthTTL)
	if err != nil {
		matrixclient.WriteError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.SetCookie(w, h.cookie(value, int(preAuthTTL/time.Second)))
	oauth := h.oauth
	oauth.Scopes = append(slices.Clone(oauth.Scopes), h.devicePrefix+h.device(state))
	http.Redirect(w, r, oauth.AuthCodeURL(state, oauth2.S256ChallengeOption(h.verifier(state))), http.StatusFound)
}

func (h classicLogin) callback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.SetCookie(w, h.cookie("", -1))
	cookie, err := r.Cookie(classicCookie)
	if err != nil {
		matrixclient.WriteError(w, matrixclient.Forbidden("Classic sign-in state is missing"))
		return
	}
	state, err := h.parse(cookie.Value, "browser")
	q := r.URL.Query()
	if err != nil || !slices.Equal(q["state"], []string{state.ID}) || len(q["code"]) != 1 || q.Get("code") == "" {
		matrixclient.WriteError(w, matrixclient.Forbidden("Classic sign-in was refused"))
		return
	}
	loginToken, err := h.sign(state.ID, "login", q.Get("code"), time.Minute)
	if err != nil {
		matrixclient.WriteError(w, err)
		return
	}
	// Only the stock app's registered deep link receives the short-lived exchange token.
	http.Redirect(w, r, classicApp+"?loginToken="+url.QueryEscape(loginToken), http.StatusFound)
}

// Classic device identifiers are opaque Matrix wire values.
type classicWireDevice string

type classicLoginInput struct {
	Type            string            `json:"type"`
	Token           string            `json:"token"`
	RequestedDevice classicWireDevice `json:"device_id"`
}

func (h classicLogin) login(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var input classicLoginInput
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.maxBody))
	if err == nil {
		_, err = app.DecodeStrictJSON(body, &input, "type", "token", "device_id", "initial_device_display_name")
	}
	if err != nil || input.Type != "m.login.token" {
		matrixclient.WriteError(w, matrixclient.BadJSON("Classic sign-in needs an SSO login token"))
		return
	}
	state, err := h.parse(input.Token, "login")
	if err != nil {
		matrixclient.WriteError(w, matrixclient.Forbidden("invalid or expired Classic login token"))
		return
	}
	device := h.device(state.ID)
	if input.RequestedDevice != "" && input.RequestedDevice != classicWireDevice(device) {
		matrixclient.WriteError(w, matrixclient.InvalidParam("Classic SSO assigns the device"))
		return
	}
	ctx := r.Context()
	// Hydra consumes the authorization code once. Neither a reused token nor a raw code without the server's PKCE verifier can sign in.
	token, err := h.oauth.Exchange(h.oidc.httpContext(ctx), state.Code, oauth2.VerifierOption(h.verifier(state.ID)))
	if err != nil {
		var response *oauth2.RetrieveError
		if errors.As(err, &response) && response.ErrorCode == "invalid_grant" {
			matrixclient.WriteError(w, matrixclient.Forbidden("Classic login token is no longer valid"))
		} else {
			matrixclient.WriteError(w, matrixclient.Unavailable(time.Second))
		}
		return
	}
	p, err := h.provider.Authenticate(ctx, token.AccessToken)
	if err != nil && !errors.Is(err, app.ErrUnauthenticated) {
		matrixclient.WriteError(w, matrixclient.Unavailable(time.Second))
		return
	}
	if err != nil || p.ClientID != classicClient || p.DeviceID != device {
		matrixclient.WriteError(w, matrixclient.Forbidden("Classic device grant was refused"))
		return
	}
	matrixclient.WriteJSON(w, http.StatusOK, map[string]string{
		"user_id": h.ids.User(p.EffectiveID), "device_id": p.DeviceID, "access_token": token.AccessToken,
	})
}

type classicState struct {
	Code string `json:"code,omitempty"`
	jwt.RegisteredClaims
}

func (h classicLogin) sign(state, purpose, code string, ttl time.Duration) (string, error) {
	claims := classicState{Code: code, RegisteredClaims: jwt.RegisteredClaims{
		ID: state, Subject: purpose, ExpiresAt: jwt.NewNumericDate(time.Now().Add(ttl)),
	}}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(h.key)
}

func (h classicLogin) parse(raw, purpose string) (*classicState, error) {
	state := &classicState{}
	_, err := jwt.ParseWithClaims(raw, state, func(*jwt.Token) (any, error) { return h.key, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithExpirationRequired(), jwt.WithSubject(purpose))
	return state, err
}

func (h classicLogin) verifier(state string) string {
	return base64.RawURLEncoding.EncodeToString(classicDigest(h.key, "oauth-pkce:"+state))
}

func (h classicLogin) device(state string) string {
	return base64.RawURLEncoding.EncodeToString(classicDigest(h.key, "device:"+state)[:16])
}

func (h classicLogin) cookie(value string, age int) *http.Cookie {
	return &http.Cookie{ //nolint:gosec // HTTPS is the configured callback; HTTP is used in local development.
		Name: classicCookie, Value: value, Path: classicCallback, MaxAge: age, Secure: h.secure, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	}
}

func classicDigest(key []byte, value string) []byte {
	sum := hmac.New(sha256.New, key)
	_, _ = sum.Write([]byte("alkemio:matrix:classic:" + value))
	return sum.Sum(nil)
}
