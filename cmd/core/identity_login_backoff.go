package main

import (
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"

	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

const (
	kratosLoginFlowPath  = "/ory/kratos/public/self-service/login"
	kratosLoginResetPath = "/internal/kratos/login-backoff/after-login"
)

func loginBackoffProxy(upstream string, backoff app.LoginBackoff, logger *zap.Logger) (http.Handler, error) {
	base, err := url.Parse(upstream)
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return nil, logging.Diagnostic("kratos public upstream must be an HTTP URL for login flow forwarding")
	}
	proxy := &httputil.ReverseProxy{
		// The HTTP boundary records the failure. Proxy diagnostics can contain raw provider responses.
		ErrorLog: log.New(io.Discard, "", 0),
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Path = "/self-service/login"
			r.Out.URL.RawPath = ""
			r.SetURL(base)
		},
	}
	return httpadapter.LoginBackoffProxy(backoff, proxy, logger), nil
}
