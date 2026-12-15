package http

import (
	"crypto/subtle"
	"encoding/hex"
	"html/template"
	"net/http"
	"net/url"
)

// The sign-in consent screen names what the user grants before an openly registered OAuth client gets a device, or
// before a Classic login token goes to the address the app gave. Wording follows matrix-authentication-service's
// templates/pages/consent.html. A double-submit cookie binds the decision to the browser that saw the page.
const signinConsentCookie = "alkemio_signin_consent"

type signinConsentView struct {
	Heading, Text, Return string
	Action                string
	Fields                map[string]string
	CSRF                  string
	Done                  bool
}

var signinConsentTemplate = template.Must(template.New("signin-consent").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Allow access</title><body><main>
<h1>{{.Heading}}</h1>{{if .Text}}<p>{{.Text}}</p>{{end}}{{if .Return}}<p>You will be returned to {{.Return}}.</p>{{end}}
{{if not .Done}}<p>Only continue if you started this sign-in and recognise this site.</p>{{end}}
{{if not .Done}}<form method="post" action="{{.Action}}">{{range $k, $v := .Fields}}<input type="hidden" name="{{$k}}" value="{{$v}}">{{end}}
<input type="hidden" name="csrf" value="{{.CSRF}}">
<button type="submit" name="decision" value="continue">Continue</button>
<button type="submit" name="decision" value="cancel">Cancel</button></form>{{end}}
</main></body></html>`))

// renderSigninConsent shows the page with a CSRF token of its own: each page view mints a token and sets it in a cookie
// named after it, so consent pages loaded at the same time never overwrite each other's token.
func renderSigninConsent(w http.ResponseWriter, view signinConsentView, secure bool) {
	signinPageHeaders(w)
	if !view.Done {
		token, err := randomHex()
		if err != nil {
			http.Error(w, "temporarily_unavailable", http.StatusServiceUnavailable)
			return
		}
		view.CSRF = token
		http.SetCookie(w, &http.Cookie{Name: signinConsentCookieName(token), Value: token, Path: view.Action, //nolint:gosec // HTTPS in deployments; HTTP in local development.
			Secure: secure, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	}
	_ = signinConsentTemplate.Execute(w, view)
}

// signinPageHeaders are the device page's headers without form-action: browsers apply form-action to every redirect
// after the form is posted, and the sign-in must end at the client's own redirect URI (another origin or app scheme).
func signinPageHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
}

// signinConsentCookieName is the cookie that carries one page's token.
func signinConsentCookieName(token string) string { return signinConsentCookie + "_" + token[:16] }

// signinDecision reads a posted decision: "continue" or "cancel" from the browser holding that page's CSRF cookie;
// anything else is "". The page's cookie is cleared; other open consent pages keep theirs.
func signinDecision(w http.ResponseWriter, r *http.Request) string {
	if r.ParseForm() != nil || len(r.PostForm["csrf"]) != 1 {
		return ""
	}
	token := r.PostForm.Get("csrf")
	if len(token) != 64 || !isHex(token) {
		return ""
	}
	cookie, err := r.Cookie(signinConsentCookieName(token))
	if err != nil || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(token)) != 1 {
		return ""
	}
	http.SetCookie(w, &http.Cookie{Name: cookie.Name, Path: r.URL.Path, MaxAge: -1, //nolint:gosec // clears the cookie; it carries no value.
		HttpOnly: true, SameSite: http.SameSiteStrictMode})
	switch d := r.PostForm.Get("decision"); d {
	case "continue", "cancel":
		return d
	}
	return ""
}

func isHex(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil
}

// signinDestination is where access goes, as Synapse names it: the host of a web address, otherwise
// scheme://host/path.
func signinDestination(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return raw
	}
	if u.Scheme == "https" || u.Scheme == "http" {
		return u.Host
	}
	if u.Host == "" { // io.element.android:/ names no host
		return u.Scheme + ":" + u.Path + u.Opaque
	}
	return u.Scheme + "://" + u.Host + u.Path
}

func (h *oidcProviderHandlers) consent(w http.ResponseWriter, r *http.Request) {
	challenge := r.URL.Query().Get("consent_challenge")
	page, err := h.svc.ConsentPrompt(r.Context(), challenge)
	if h.failed(w, r, err) {
		return
	}
	if page != nil {
		text := "This will set up " + page.ClientName + " (" + signinDestination(page.ClientURI) + ") with your Alkemio account."
		if page.ClientURI == "" {
			text = "This will set up " + page.ClientName + " with your Alkemio account."
		}
		renderSigninConsent(w, signinConsentView{Heading: "Continue to " + page.ClientName + "?", Text: text,
			Return: signinDestination(page.Redirect), Action: "/api/oidc/consent",
			Fields: map[string]string{"consent_challenge": challenge}}, h.sc.CookieSecure)
		return
	}
	to, err := h.svc.Consent(r.Context(), challenge, false)
	if !h.failed(w, r, err) {
		redirectOIDC(w, r, to)
	}
}

// consentDecision completes or cancels a registered client's consent from the page.
func (h *oidcProviderHandlers) consentDecision(w http.ResponseWriter, r *http.Request) {
	decision := signinDecision(w, r)
	challenge := r.PostForm.Get("consent_challenge")
	var to string
	var err error
	switch decision {
	case "continue":
		to, err = h.svc.Consent(r.Context(), challenge, true)
	case "cancel":
		to, err = h.svc.DenyConsent(r.Context(), challenge)
	default:
		http.Error(w, "invalid consent decision", http.StatusBadRequest)
		return
	}
	if !h.failed(w, r, err) {
		redirectOIDC(w, r, to)
	}
}
