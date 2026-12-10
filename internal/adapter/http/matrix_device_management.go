package http

import (
	"context"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/devtoken"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/identity"
)

const (
	matrixDeviceManagementPath = "/api/oidc/matrix/devices"
	matrixDeviceListAction     = "org.matrix.devices_list"
	matrixDeviceViewAction     = "org.matrix.device_view"
	matrixDeviceDeleteAction   = "org.matrix.device_delete"
)

type matrixDeviceManagement struct {
	deps    Deps
	tokens  *matrixclient.SyncTokens
	account string
}

func mountMatrixDeviceManagement(r chi.Router, d Deps) (string, error) {
	if d.MatrixDeviceDirectory == nil || d.Matrix.ServerName == "" {
		return "", nil
	}
	tokens, err := matrixclient.NewSyncTokens(devtoken.DecodeKey(d.Matrix.Sync.TokenKey))
	if err != nil {
		return "", err
	}
	h := &matrixDeviceManagement{
		deps: d, tokens: tokens, account: strings.TrimRight(d.PublicOrigin, "/") + matrixDeviceManagementPath,
	}
	r.Get(matrixDeviceManagementPath, h.serve)
	r.Post(matrixDeviceManagementPath, h.serve)
	return h.account, nil
}

func devicePageHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
}

func (h *matrixDeviceManagement) serve(w http.ResponseWriter, r *http.Request) {
	devicePageHeaders(w)
	in, err := h.request(w, r)
	if err != nil {
		deviceManagementError(w, err)
		return
	}
	ctx, browser, cookie, err := h.browser(r)
	if errors.Is(err, domain.ErrNotFound) && r.Method == http.MethodGet {
		back := h.account
		if in.session != "" {
			back = h.returnURL(in)
		} else if q := r.URL.Query(); q.Has("action") {
			back += "?" + url.Values{"action": {q.Get("action")}, "device_id": q["device_id"]}.Encode()
		}
		h.login(w, r, back, false, errors.Is(err, identity.ErrSecondFactorOwed))
		return
	}
	if err != nil {
		deviceManagementError(w, err)
		return
	}
	r = r.WithContext(ctx)
	if in.session == "" {
		h.accountPage(w, r)
		return
	}
	actor := app.ActorFrom(ctx)
	if actor.Requester != in.intent.Actor || actor.Effective != in.intent.Actor || actor.KratosID != in.intent.Subject {
		deviceManagementError(w, domain.ErrForbidden)
		return
	}
	h.finish(w, r, in, browser.AuthenticatedAt, cookie)
}

type deviceRequest struct {
	session, proof string
	intent         matrixclient.DeviceRemovalIntent
}

func (h *matrixDeviceManagement) request(w http.ResponseWriter, r *http.Request) (deviceRequest, error) {
	in := deviceRequest{session: r.URL.Query().Get("session")}
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, h.deps.Matrix.MaxRequestBytes)
		if err := r.ParseForm(); err != nil || len(r.PostForm["session"]) != 1 || len(r.PostForm["proof"]) != 1 {
			return in, domain.ErrInvalid
		}
		in.session, in.proof = r.PostForm.Get("session"), r.PostForm.Get("proof")
	}
	if in.session == "" && r.Method == http.MethodGet {
		return in, nil
	}
	intent, err := h.tokens.OpenDeviceRemoval(in.session)
	if err != nil {
		return in, domain.ErrForbidden
	}
	in.intent = intent
	return in, nil
}

func (h *matrixDeviceManagement) finish(w http.ResponseWriter, r *http.Request, in deviceRequest, authenticatedAt time.Time, cookie string) {
	fresh := authenticatedAt.After(in.intent.IssuedAt)
	if r.Method == http.MethodGet {
		if !fresh {
			h.login(w, r, h.returnURL(in), true, false)
			return
		}
		h.render(w, devicePage{Target: in.intent.DeviceID, Intent: in.session, Proof: h.tokens.DeviceConfirmation(in.session, cookie)})
		return
	}
	if !fresh || !h.tokens.MatchesDeviceConfirmation(in.session, cookie, in.proof) {
		deviceManagementError(w, domain.ErrForbidden)
		return
	}
	if err := h.deps.OIDCProvider.RevokeOwnedMatrixDevice(r.Context(), in.intent.DeviceID); err != nil {
		deviceManagementError(w, err)
		return
	}
	h.render(w, devicePage{Done: true})
}

func (h *matrixDeviceManagement) accountPage(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	action := query.Get("action")
	if action == "" || action == matrixDeviceListAction {
		ids, err := h.deps.MatrixDeviceDirectory.LiveMatrixDeviceIDs(r.Context())
		if err != nil {
			deviceManagementError(w, err)
			return
		}
		h.render(w, devicePage{Devices: ids})
		return
	}
	ids := query["device_id"]
	if (action != matrixDeviceViewAction && action != matrixDeviceDeleteAction) || len(ids) != 1 || ids[0] == "" {
		deviceManagementError(w, domain.ErrInvalid)
		return
	}
	grant, err := app.OwnedMatrixDeviceGrant(r.Context(), h.deps.OIDCProvider.Devices, ids[0])
	if err == nil && grant.State != app.DeviceGrantLive {
		err = domain.ErrNotFound
	}
	if err != nil {
		deviceManagementError(w, err)
		return
	}
	if action == matrixDeviceViewAction {
		h.render(w, devicePage{Devices: ids})
		return
	}
	actor := app.ActorFrom(r.Context())
	intent := matrixclient.DeviceRemovalIntent{Actor: actor.Effective, Subject: actor.KratosID, DeviceID: ids[0], IssuedAt: time.Now()}
	session, err := h.tokens.SealDeviceRemoval(intent)
	if err != nil {
		deviceManagementError(w, err)
		return
	}
	h.login(w, r, h.returnURL(deviceRequest{intent: intent, session: session}), true, false)
}

func (h *matrixDeviceManagement) browser(r *http.Request) (context.Context, *identity.Session, string, error) {
	cookies := r.CookiesNamed(h.deps.KratosSessionCookieName)
	if len(cookies) == 0 {
		return nil, nil, "", domain.ErrNotFound
	}
	if len(cookies) != 1 || cookies[0].Value == "" {
		return nil, nil, "", domain.ErrForbidden
	}
	ctx, browser, err := h.deps.OIDCProvider.MatrixDeviceBrowserSession(
		r.Context(), cookies[0].String(), h.deps.MatrixBrowserActor, h.deps.SecondFactorWays,
	)
	return ctx, browser, cookies[0].Value, err
}

func (h *matrixDeviceManagement) returnURL(in deviceRequest) string {
	return h.account + "?" + url.Values{"session": {in.session}}.Encode()
}

func (h *matrixDeviceManagement) login(w http.ResponseWriter, r *http.Request, back string, refresh, secondStep bool) {
	params := url.Values{"return_to": {back}}
	if refresh {
		params.Set("refresh", "true")
	}
	if secondStep {
		params.Set("aal", "aal2")
	}
	http.Redirect(w, r, h.deps.OIDCProvider.KratosLoginURL+"?"+params.Encode(), http.StatusFound) //nolint:gosec // configured login and return hosts
}

func deviceManagementError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		http.Error(w, "Device or session not found", http.StatusNotFound)
	case errors.Is(err, domain.ErrForbidden), errors.Is(err, app.ErrUnauthenticated), errors.Is(err, app.ErrSecondFactorRequired):
		http.Error(w, "Device removal or authentication refused", http.StatusForbidden)
	case errors.Is(err, domain.ErrInvalid):
		http.Error(w, "Invalid device request", http.StatusBadRequest)
	default:
		http.Error(w, "Device management temporarily unavailable", http.StatusServiceUnavailable)
	}
}

type devicePage struct {
	Devices []string
	Target  string
	Intent  string
	Proof   string
	Done    bool
}

var devicePageTemplate = template.Must(template.New("matrix-devices").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Matrix devices</title><body><main>
{{if .Done}}<h1>Device removal complete</h1><a href="/api/oidc/matrix/devices">View devices</a>
{{else if .Intent}}<h1>Remove devices?</h1><p>These devices will be signed out.</p>
<p>{{.Target}}</p>
<form method="post"><input type="hidden" name="session" value="{{.Intent}}">
<input type="hidden" name="proof" value="{{.Proof}}"><button type="submit">Remove</button></form>
{{else}}<h1>Matrix devices</h1>{{if .Devices}}<ul>{{range .Devices}}<li>{{.}} <a href="?action=org.matrix.device_delete&amp;device_id={{.}}">Remove</a></li>{{end}}</ul>
{{else}}<p>No active Matrix devices.</p>{{end}}{{end}}
</main></body></html>`))

func (h *matrixDeviceManagement) render(w http.ResponseWriter, view devicePage) {
	if err := devicePageTemplate.Execute(w, view); err != nil {
		h.deps.Logger.Debug("matrix device page interrupted")
	}
}
