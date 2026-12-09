//go:build vips

package alkemio

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestTheReturnLandsOnTheDocumentsPage checks that only the gateway's final redirect to its configured return URL is landed, on the page
// and attempt its client state names; any other redirect is untouched, and a page that is no local path is refused.
func TestTheReturnLandsOnTheDocumentsPage(t *testing.T) {
	home, err := url.Parse("https://web.example/")
	require.NoError(t, err)
	attempt := uuid.New()
	returned := func(page string) string {
		state := strings.Join([]string{attempt.String(), uuid.NewString(), strings.Repeat("ab", 32), page}, ".")
		return "https://web.example/?" + url.Values{"clientState": {state}, "correlationId": {"c"}}.Encode()
	}
	land := func(code int, location string) (int, string) {
		response := httptest.NewRecorder()
		writer := &landing{ResponseWriter: response, returnURL: home}
		if location != "" {
			writer.Header().Set("Location", location)
		}
		writer.WriteHeader(code)
		return response.Code, response.Header().Get("Location")
	}
	code, location := land(http.StatusFound, returned("/space/collaboration/post/memo"))
	require.Equal(t, []any{http.StatusFound, "https://web.example/space/collaboration/post/memo?signingAttemptId=" + attempt.String()}, []any{code, location})
	for _, other := range []string{"https://provider.example/authorize?x=1", "https://web.example/other?clientState=x", "https://web.example.evil/?clientState=x", ""} {
		code, location = land(http.StatusFound, other)
		require.Equal(t, []any{http.StatusFound, other}, []any{code, location}, "not the configured return URL")
	}
	code, location = land(http.StatusBadRequest, returned("/page"))
	require.Equal(t, []any{http.StatusBadRequest, returned("/page")[:20]}, []any{code, location[:20]}, "not a redirect")
	for _, page := range []string{"//evil.example/x", "https://evil.example", "page", "", "/page?next=//evil", "/page#f", "/pa\\ge"} {
		code, location = land(http.StatusFound, returned(page))
		require.Equal(t, []any{http.StatusInternalServerError, ""}, []any{code, location}, "no local path: %q", page)
	}
	code, location = land(http.StatusFound, "https://web.example/?clientState=broken")
	require.Equal(t, []any{http.StatusInternalServerError, ""}, []any{code, location}, "no client state of ours")
}
