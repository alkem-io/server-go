package app

import (
	"context"
	"net/netip"
)

type clientIPKey struct{}

// WithClientIP carries the client address the HTTP adapter derived for this request. Only that adapter sets it, from its
// one trusted-proxy rule; every consumer (rate limit, request log, audit) reads it here and never re-derives it.
func WithClientIP(ctx context.Context, ip netip.Addr) context.Context {
	return context.WithValue(ctx, clientIPKey{}, ip)
}

// ClientIPFrom returns the derived client address, or the zero Addr when no address was derived (a request that did not
// pass the adapter's client-IP middleware, or a peer address that could not be parsed). Callers treat the zero value as
// "unknown" and never fall back to a header.
func ClientIPFrom(ctx context.Context) netip.Addr {
	ip, _ := ctx.Value(clientIPKey{}).(netip.Addr)
	return ip
}

type serviceCallerKey struct{}

// WithServiceCaller marks a request that arrived on a service-to-service surface (the internal routes, the Hydra-called
// hook): the address derived for it is the calling service's, never an end user's. The route declares the surface; nothing
// inspects the address.
func WithServiceCaller(ctx context.Context) context.Context {
	return context.WithValue(ctx, serviceCallerKey{}, true)
}

// EndUserIPFrom is the address of the END USER behind the request: the derived client address, except on a
// service-to-service surface, where it is the zero Addr. Records of a person's address (audit client_ip) use this and
// never ClientIPFrom, so a service's address can never be written as a user's.
func EndUserIPFrom(ctx context.Context) netip.Addr {
	if service, _ := ctx.Value(serviceCallerKey{}).(bool); service {
		return netip.Addr{}
	}
	return ClientIPFrom(ctx)
}
