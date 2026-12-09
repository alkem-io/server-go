package matrixclient

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
)

type clientInstanceKey struct{}

func ClientInstanceFrom(ctx context.Context) (uuid.UUID, bool) {
	instance, ok := ctx.Value(clientInstanceKey{}).(uuid.UUID)
	return instance, ok && instance != uuid.Nil
}

func sessionPlatformOrigin(value string) (string, error) {
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || u.User != nil || strings.Contains(u.Host, "*") ||
		(u.Scheme != "https" && u.Scheme != "http") || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("invalid Matrix session platform origin")
	}
	return u.Scheme + "://" + u.Host, nil
}

func SessionInstanceBoundary(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		values := r.Header.Values("X-Alkemio-Client-Instance")
		if len(values) != 1 {
			WriteError(w, InvalidParam("one client instance UUID required"))
			return
		}
		instance, err := uuid.Parse(values[0])
		if err != nil || instance == uuid.Nil || instance.String() != values[0] {
			WriteError(w, InvalidParam("client instance must be a canonical UUID"))
			return
		}
		if values := r.Header.Values("X-Alkemio-Client"); len(values) != 1 || values[0] != "web" {
			WriteError(w, Forbidden("X-Alkemio-Client: web required"))
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientInstanceKey{}, instance)))
	})
}
