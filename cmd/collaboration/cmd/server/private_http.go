package main

import (
	"net/http"
	"time"

	httpAdapter "github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/inbound/http"
)

func newPrivateHTTPServer(addr string, handler http.Handler) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{
		Protocols:         protocols,
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       httpAdapter.MemoReadTimeout,
		WriteTimeout:      13 * time.Second,
		IdleTimeout:       10 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
}
