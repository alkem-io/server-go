// Package alkemio adopts the imported trust gateway into cmd/file: its session store over the pending attestation row and its
// mount on cmd/file's listeners. Everything else of the gateway runs as imported.
package alkemio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/file/trust-gateway/internal/config"
	"github.com/alkem-io/server-go/cmd/file/trust-gateway/internal/session"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	internalconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/secretbox"
)

// CallbackPath is the provider's return route, the one gateway route on cmd/file's public listener.
const CallbackPath = config.OAuthCallbackPath

// Signer is the mounted gateway: the handler of its provider callback and, in process, the start of a journey on the preview's bytes
// and the SDK's answer on a PDF's signatures.
type Signer struct {
	http.Handler
	Start  func(start app.SigningStart, preview uuid.UUID, pdf []byte) (redirectURL string, expiresAt time.Time, err error)
	Verify func(pdf []byte) (integrity bool, reasons []string, err error)
}

// Store is the gateway's session.Store over the pending attestation row, with Memory's meaning, so any cmd/file replica resumes
// a journey. Like Memory's, its methods carry no context and most no error: a database failure
// fails the request.
type Store struct {
	Context context.Context //nolint:containedctx // Memory's methods carry no context: cmd/file's run context, as the system actor
	Rows    *postgres.Store
	Stage   func(ctx context.Context, body io.Reader, declared string, skipImages bool) (app.TrustedFileStage, error)
	Keys    internalconfig.SecretBox // seals the SDK's handle at rest
}

// value is the stored value while the attempt is pending: its deadline and the journey, the published result's
// file in place of its bytes and the SDK's handle sealed; core's final transaction clears it.
type value struct {
	Deadline      time.Time        `json:"deadline"`
	CorrelationID string           `json:"correlationId"`
	Gateway       *session.Session `json:"gateway,omitempty"`
	PreviewFileID uuid.UUID        `json:"previewFileId"`
	PreviewHash   string           `json:"previewHash"`
	ResultFileID  *uuid.UUID       `json:"resultFileId,omitempty"`
}

// clientState is what Mount sends with a journey: <attestation>.<preview file>.<SHA-256 of the preview>.<page>.
type clientState struct {
	attestation, preview uuid.UUID
	hash, page           string
}

func parseClientState(state string) (parsed clientState, err error) {
	parts := strings.SplitN(state, ".", 4)
	if len(parts) != 4 {
		return clientState{}, fmt.Errorf("client state has %d parts: %w", len(parts), domain.ErrInvalid)
	}
	if parsed.attestation, err = uuid.Parse(parts[0]); err == nil {
		parsed.preview, err = uuid.Parse(parts[1])
	}
	parsed.hash, parsed.page = parts[2], parts[3]
	return parsed, err
}

func must(err error) {
	if err != nil {
		panic(fmt.Errorf("signing session store: %w", err))
	}
}

// encode is the journey as its row stores it: the SDK's handle sealed under the attestation's id, which New wrote the row by.
func (s *Store) encode(gateway *session.Session, result *uuid.UUID) []byte {
	state, err := parseClientState(gateway.ClientState)
	must(err)
	stored := *gateway
	stored.ResultPDF = nil
	if len(stored.Handle) > 0 {
		stored.Handle = secretbox.Seal(s.Keys.Keys[s.Keys.ActiveVersion], state.attestation, stored.Handle)
	}
	out, err := json.Marshal(value{Deadline: gateway.ExpiresAt, CorrelationID: gateway.CorrelationID, Gateway: &stored,
		PreviewFileID: state.preview, PreviewHash: state.hash, ResultFileID: result})
	must(err)
	return out
}

// decode reads a stored journey, its handle opened with the row's own id, and applies Memory's expiry (store.go:214-225 at v0.2.2); the
// reads select only rows still holding the gateway's session.
func (s *Store) decode(row postgres.SigningSessionRow, err error) (*session.Session, error) {
	if errors.Is(err, domain.ErrNotFound) {
		return nil, session.ErrNotFound
	}
	must(err)
	var stored value
	must(json.Unmarshal(row.Session, &stored))
	gateway := stored.Gateway
	if len(gateway.Handle) > 0 {
		gateway.Handle, err = secretbox.Open(s.Keys.Keys, row.ID, gateway.Handle)
		must(err)
	}
	if !gateway.Terminal() && time.Now().After(gateway.ExpiresAt) {
		gateway.Status, gateway.Reason, gateway.Handle, gateway.OAuthState = session.StatusFailed, "session_expired", nil, ""
	}
	return gateway, nil
}

// New opens the journey on the pending attestation its client state names, while that is fresh and before its deadline.
func (s *Store) New(correlationID, oauthState, clientState, conformance string, ttl time.Duration) *session.Session {
	ctx := s.Context
	now := time.Now()
	gateway := &session.Session{CorrelationID: correlationID, OAuthState: oauthState, ClientState: clientState,
		Status: session.StatusAuthorizing, Conformance: conformance, CreatedAt: now, ExpiresAt: now.Add(ttl)}
	state, err := parseClientState(clientState)
	must(err)
	opened, err := s.Rows.OpenSigningSession(ctx, state.attestation, s.encode(gateway, nil))
	if err == nil && !opened {
		err = fmt.Errorf("attestation %s is no fresh pending attempt: %w", state.attestation, domain.ErrNotFound)
	}
	must(err)
	return gateway
}

func (s *Store) GetByState(oauthState string) (*session.Session, error) {
	ctx := s.Context
	gateway, err := s.decode(s.Rows.SigningSessionByState(ctx, oauthState))
	if err == nil && gateway.OAuthState == "" { // an expired journey holds no state, as Memory's expiry de-indexes it
		return nil, session.ErrNotFound
	}
	return gateway, err
}

// ViewByID leaves out the PDF: only the unmounted result route served it.
func (s *Store) ViewByID(correlationID string) (session.View, error) {
	ctx := s.Context
	gateway, err := s.decode(s.Rows.SigningSession(ctx, correlationID))
	if err != nil {
		return session.View{}, err
	}
	return session.View{CorrelationID: gateway.CorrelationID, ClientState: gateway.ClientState, Status: gateway.Status,
		Reason: gateway.Reason, Evidence: gateway.Evidence}, nil
}

// ConsumeForResume claims a live state once, across processes, by emptying it in one conditional write; a lost claim is
// ErrTerminal when the attempt has ended or expired, else ErrResuming, as Memory answers.
func (s *Store) ConsumeForResume(gateway *session.Session) ([]byte, error) {
	ctx := s.Context
	if gateway.Terminal() {
		return nil, session.ErrTerminal
	}
	consumed := *gateway
	consumed.OAuthState = ""
	claimed, err := s.Rows.ConsumeSigningState(ctx, gateway.CorrelationID, gateway.OAuthState, s.encode(&consumed, nil))
	must(err)
	if !claimed {
		if current, err := s.decode(s.Rows.SigningSession(ctx, gateway.CorrelationID)); err != nil || current.Terminal() {
			return nil, session.ErrTerminal
		}
		return nil, session.ErrResuming
	}
	gateway.OAuthState = ""
	return append([]byte(nil), gateway.Handle...), nil
}

// Update stores the mutated journey; the mutation that completes it publishes its PDF instead.
func (s *Store) Update(gateway *session.Session, mutate func()) {
	mutate()
	if gateway.Status == session.StatusCompleted {
		s.publish(gateway)
		return
	}
	s.write(gateway)
}

func (s *Store) SetState(gateway *session.Session, oauthState string) {
	gateway.OAuthState = oauthState
	s.write(gateway)
}

// Finalize scrubs as Memory does; a completed journey was stored scrubbed by its publication.
func (s *Store) Finalize(gateway *session.Session) {
	gateway.OAuthState, gateway.Handle = "", nil
	if gateway.Status != session.StatusCompleted {
		s.write(gateway)
	}
}

// write stores the journey while its attempt is pending; an ended attempt has nothing left to store.
func (s *Store) write(gateway *session.Session) {
	ctx := s.Context
	_, err := s.Rows.WriteSigningSession(ctx, gateway.CorrelationID, s.encode(gateway, nil))
	must(err)
}

// publish stores the PDF and the completed, already scrubbed journey naming it in one transaction; an attempt that ended
// first keeps neither.
func (s *Store) publish(gateway *session.Session) {
	ctx := s.Context
	stage, err := s.Stage(ctx, bytes.NewReader(gateway.ResultPDF), "application/pdf", true)
	must(err)
	defer func() { _ = stage.Discard() }()
	scrubbed := *gateway
	scrubbed.OAuthState, scrubbed.Handle = "", nil
	err = s.Rows.PublishSigningResult(ctx, gateway.CorrelationID, stage, func(file uuid.UUID) []byte { return s.encode(&scrubbed, &file) })
	if !errors.Is(err, domain.ErrNotFound) {
		must(err)
	}
}
