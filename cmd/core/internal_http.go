package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/logging"
)

func buildInternalServer(address string, handler http.Handler) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true) // Traefik's cleartext ForwardAuth client uses HTTP/1.1.
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{Addr: address, Handler: handler, Protocols: protocols, ReadHeaderTimeout: 10 * time.Second}
}

func serveCoreHTTP(ctx context.Context, public, internal *http.Server, logger *zap.Logger) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	publicListener, err := net.Listen("tcp", public.Addr)
	if err != nil {
		return logging.Diagnostic("public listener").Wrap(err)
	}
	defer func() { _ = publicListener.Close() }()
	internalListener, err := net.Listen("tcp", internal.Addr)
	if err != nil {
		return logging.Diagnostic("internal listener").Wrap(err)
	}
	defer func() { _ = internalListener.Close() }()
	failures := make(chan error, 2)
	go func() {
		logger.Info("http server listening", zap.String("address", publicListener.Addr().String()),
			zap.Int("port", publicListener.Addr().(*net.TCPAddr).Port))
		if err := public.Serve(publicListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			failures <- logging.Diagnostic("serve public HTTP").Wrap(err)
		}
	}()
	go func() {
		logger.Info("internal h2c server listening", zap.String("address", internalListener.Addr().String()),
			zap.Int("port", internalListener.Addr().(*net.TCPAddr).Port))
		if err := internal.Serve(internalListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			failures <- logging.Diagnostic("serve internal HTTP").Wrap(err)
		}
	}()
	var failure error
	select {
	case failure = <-failures:
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return errors.Join(failure, logging.Diagnostic("shut down public HTTP").Wrap(public.Shutdown(shutdown)),
		logging.Diagnostic("shut down internal HTTP").Wrap(internal.Shutdown(shutdown)))
}

// endSocketsWith ends an upgraded request when serving ends: Shutdown leaves hijacked connections open, and a rolling
// deploy must move subscription sockets to another pod.
func endSocketsWith(serving context.Context, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "" {
			next.ServeHTTP(w, r)
			return
		}
		ctx, end := context.WithCancel(r.Context())
		defer context.AfterFunc(serving, end)()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
