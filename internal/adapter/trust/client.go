// Package trust is core's client of the two signing routes cmd/file serves on its internal listener, one call per intent:
// plain h2c with no key, 30 s a call (legacy trust.gateway.client.ts:21); a transport failure,
// no signer mounted, or an answer outside the contract is UNAVAILABLE.
package trust

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

type Client struct {
	origin string
	http   *http.Client
}

func New(origin string) *Client {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return &Client{origin: origin, http: &http.Client{Timeout: app.TrustCallTimeout, Transport: &http.Transport{Protocols: protocols}}}
}

// Start has the document rendered, stored as the attempt's preview and its journey started.
func (c *Client) Start(ctx context.Context, document uuid.UUID, start app.SigningStart) (journey app.SigningJourney, err error) {
	payload, _ := json.Marshal(start) // ids and strings always marshal
	err = c.post(ctx, "/internal/document/"+document.String()+"/signature", payload, &journey)
	if err == nil && (journey.Preview == uuid.Nil || journey.RedirectURL == "" || journey.ExpiresAt.IsZero()) {
		err = fmt.Errorf("signature start: incomplete answer: %w", domain.ErrUnavailable)
	}
	return journey, err
}

// Verify asks whether the signatures of a stored PDF are intact.
func (c *Client) Verify(ctx context.Context, file uuid.UUID) (bool, []string, error) {
	var answer struct {
		Integrity *bool
		Reasons   []string
	}
	err := c.post(ctx, "/internal/file/"+file.String()+"/verification", nil, &answer)
	if err == nil && answer.Integrity == nil {
		err = fmt.Errorf("verification: no integrity: %w", domain.ErrUnavailable)
	}
	if err != nil {
		return false, nil, err
	}
	return *answer.Integrity, answer.Reasons, nil
}

func (c *Client) post(ctx context.Context, path string, payload []byte, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	logging.ForwardCorrelation(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w: %w", path, domain.ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var refusal struct {
		Code    app.PDFSigningRefusal
		Message string
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%s: status 404: %w", path, domain.ErrNotFound)
	case resp.StatusCode == http.StatusUnprocessableEntity && json.NewDecoder(resp.Body).Decode(&refusal) == nil && refusal.Message != "":
		switch refusal.Code {
		case app.PDFCertifiedNoChanges, app.PDFCosigningNotAvailable:
			return refusal.Code
		}
		return &app.ValidationError{Message: refusal.Message, Cause: app.ErrValidation} // the document's refusal
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("%s: status %d: %w", path, resp.StatusCode, domain.ErrUnavailable)
	case json.NewDecoder(resp.Body).Decode(into) != nil:
		return fmt.Errorf("%s: unreadable answer: %w", path, domain.ErrUnavailable)
	}
	return nil
}
