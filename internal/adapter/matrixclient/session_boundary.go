package matrixclient

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

func sessionPlatformOrigin(value string) (string, error) {
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || u.User != nil || strings.Contains(u.Host, "*") ||
		(u.Scheme != "https" && u.Scheme != "http") || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("invalid Matrix session platform origin")
	}
	return u.Scheme + "://" + u.Host, nil
}

// webClientBoundary admits a platform-session request only with exactly one `X-Alkemio-Client: web`. The custom
// header makes a cross-site browser request preflight, which the platform-origin CORS policy then refuses.
func webClientBoundary(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if values := r.Header.Values("X-Alkemio-Client"); len(values) != 1 || values[0] != "web" {
			WriteError(w, Forbidden("X-Alkemio-Client: web required"))
			return
		}
		next.ServeHTTP(w, r)
	})
}
