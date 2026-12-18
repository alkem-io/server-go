package kratos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/google/uuid"
)

// NativePasswordLogin uses the same native Kratos flow as legacy. The session token stays with Kratos.
func (c *Client) NativePasswordLogin(ctx context.Context, email, password string) (uuid.UUID, int, error) {
	var flow struct{ ID uuid.UUID }
	status, err := c.nativeLoginRequest(ctx, http.MethodGet, "/self-service/login/api", nil, &flow)
	if err != nil || status != http.StatusOK || flow.ID == uuid.Nil {
		return uuid.Nil, http.StatusServiceUnavailable, errors.New("could not create a native Kratos login flow")
	}
	body, err := json.Marshal(map[string]string{"method": "password", "identifier": email, "password": password})
	if err != nil {
		return uuid.Nil, http.StatusServiceUnavailable, err
	}
	var result struct {
		Session struct {
			Identity struct{ ID uuid.UUID }
		}
	}
	query := url.Values{"flow": {flow.ID.String()}}
	status, err = c.nativeLoginRequest(ctx, http.MethodPost, "/self-service/login?"+query.Encode(), body, &result)
	return result.Session.Identity.ID, status, err
}

func (c *Client) nativeLoginRequest(ctx context.Context, method, path string, body []byte, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.publicURL+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close() //nolint:errcheck // read-only response body
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}
