package http

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

const issuerRevocationPath = "/api/oidc/revoke"
const maxMatrixRevocationForm = 64 << 10

func MountIssuerRevocation(r chi.Router, privateURL, publicIssuer string, boundary func(http.Handler) http.Handler,
	matrixProvider *app.OIDCProvider, store app.Transactor, log *zap.Logger) error {
	proxy, err := issuerRevocationProxy(privateURL, publicIssuer)
	if err != nil {
		return err
	}
	local := boundary(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	r.Post(issuerRevocationPath, func(w http.ResponseWriter, req *http.Request) {
		ctx, cancel := context.WithTimeout(req.Context(), 15*time.Second)
		defer cancel()
		req = req.WithContext(ctx)
		if matrixProvider == nil {
			proxy.ServeHTTP(w, req)
			return
		}
		original := req.Body
		raw, err := io.ReadAll(io.LimitReader(original, maxMatrixRevocationForm+1))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		req.Body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), original))
		if len(raw) > maxMatrixRevocationForm {
			proxy.ServeHTTP(w, req)
			return
		}
		clientID, token := matrixRevocationForm(req, raw)
		if clientID == "" || token == "" {
			proxy.ServeHTTP(w, req)
			return
		}
		grant, err := matrixProvider.MatrixRevocationGrant(ctx, clientID, token)
		if err == nil && grant == nil {
			proxy.ServeHTTP(w, req)
			return
		}
		if err == nil {
			err = matrixProvider.CompleteMatrixRevocation(ctx, store, *grant)
		}
		if err != nil {
			log.Error("matrix issuer revocation failed", zap.String("cause_type", fmt.Sprintf("%T", err)))
			w.Header().Set("Access-Control-Allow-Origin", "*")
			writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
			return
		}
		local.ServeHTTP(w, req)
	})
	return nil
}

func issuerRevocationProxy(privateURL, publicIssuer string) (*httputil.ReverseProxy, error) {
	target, err := url.Parse(privateURL)
	if err != nil || target.Scheme != "http" || target.Host == "" ||
		target.User != nil || target.RawQuery != "" || target.Fragment != "" {
		return nil, fmt.Errorf("HYDRA_PUBLIC_INTERNAL_URL must name the private HTTP endpoint")
	}
	issuer, err := url.Parse(publicIssuer)
	if err != nil || target.Host == issuer.Host {
		return nil, fmt.Errorf("HYDRA_PUBLIC_INTERNAL_URL must bypass issuer ingress")
	}
	target.Path = strings.TrimRight(target.Path, "/") + "/oauth2/revoke"
	return &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			req.Out.URL.Scheme, req.Out.URL.Host = target.Scheme, target.Host
			req.Out.URL.Path, req.Out.URL.RawPath = target.Path, ""
			req.Out.Host = target.Host
			req.Out.Header.Del("Cookie")
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		},
	}, nil
}

func matrixRevocationForm(r *http.Request, raw []byte) (string, string) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/x-www-form-urlencoded" ||
		len(r.Header.Values("Authorization")) != 0 || r.URL.RawQuery != "" {
		return "", ""
	}
	form, err := url.ParseQuery(string(raw))
	if err != nil || len(form["token"]) != 1 || len(form["client_id"]) != 1 || len(form["token_type_hint"]) > 1 {
		return "", ""
	}
	if hint := form.Get("token_type_hint"); hint != "" && hint != "access_token" && hint != "refresh_token" {
		return "", ""
	}
	form.Del("token_type_hint")
	if len(form) != 2 {
		return "", ""
	}
	return form.Get("client_id"), form.Get("token")
}
