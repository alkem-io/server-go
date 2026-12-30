package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" // #nosec G505 -- the pinned provider's TOTP fixture uses HMAC-SHA1.
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The person hears of a second-factor change from the capture, whatever path stored it in Kratos: enabling and disabling
// TOTP and generating or regenerating recovery codes notify once each; using a recovery code, or a settings submission
// that keeps the factors, notifies nobody (the user, 2026-12-29: the notice moves from the settings hook to the capture).
// A factor added and removed again before Core catches up tells both, as legacy's settings hook did (the user,
// 2026-12-29: each notice comes from the capture notice's own change).
func TestSecondFactorNoticeFromTheCapture(t *testing.T) {
	// Serial: starts its own service containers.
	f := newDocumentFixture(t)
	provider := testkit.KratosCaptureWithSecondFactors(t)
	ctx := t.Context()
	const email, password = "factor-setting@example.test", "synthetic settings password"
	request := func(method, path, body, session string, want int, output any) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Session-Token", session)
		res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		require.NoError(t, err)
		defer func() { require.NoError(t, res.Body.Close()) }()
		if res.StatusCode != want {
			raw, _ := io.ReadAll(res.Body)
			require.Equal(t, want, res.StatusCode, "%s", raw)
		}
		if output != nil {
			require.NoError(t, json.NewDecoder(res.Body).Decode(output))
		}
	}
	var member struct{ ID uuid.UUID }
	request(http.MethodPost, provider.AdminURL+"/admin/identities", fmt.Sprintf(`{"schema_id":"default",
 "traits":{"email":%q,"accepted_terms":true,"name":{"first":"Notice","last":"Fixture"}},
 "credentials":{"password":{"config":{"password":%q}}},
 "verifiable_addresses":[{"value":%q,"via":"email","verified":true,"status":"completed"}]}`, email, password, email), "", http.StatusCreated, &member)
	_, err := f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2,'bound',now())`, f.member, member.ID.String())
	require.NoError(t, err)
	core, err := coreServiceActor(ctx, f.store)
	require.NoError(t, err)
	runtime, err := openIdentityCapture(ctx, config.IdentityCapture{DatabaseURL: provider.CaptureDSN, PollInterval: 25 * time.Millisecond}, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { runtime.close(ctx, 5*time.Second, zap.NewNop()) })
	require.NoError(t, runtime.initialize(ctx, f.store, kratos.NewClient(provider.AdminURL, provider.PublicURL), core, 5*time.Second,
		zaptest.NewLogger(t, zaptest.Level(zap.WarnLevel))))
	startWorker := func() (context.CancelFunc, chan error) {
		workerContext, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- runtime.service.Run(workerContext, runtime.config.PollInterval); close(done) }()
		return stop, done
	}
	stopWorker, worker := startWorker()
	t.Cleanup(func() { // before the source closes
		stopWorker()
		for range worker {
		}
	})

	notices := func() (positions []time.Time) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT (payload->>'capture_position')::timestamptz FROM outbox
 WHERE kind='identity.second_factor_changed.v1' AND aggregate_id=$1 ORDER BY id)`, f.member).Scan(&positions))
		return positions
	}
	// settle waits until the capture has taken every change Kratos stored, then counts the notices.
	settle := func(want int, why string) {
		t.Helper()
		require.Eventually(t, func() bool {
			var pending int
			err := provider.Owner.QueryRow(ctx, `SELECT count(*) FROM kratos_outbox WHERE identity_id=$1`, member.ID).Scan(&pending)
			return err == nil && pending == 0 && len(notices()) >= want
		}, 15*time.Second, 25*time.Millisecond, why)
		require.Len(t, notices(), want, why)
	}
	settle(0, "creating the identity sets up no second factor, so nobody is told")

	var loginFlow struct{ ID uuid.UUID }
	request(http.MethodGet, provider.PublicURL+"/self-service/login/api", "", "", http.StatusOK, &loginFlow)
	var login struct {
		Token string `json:"session_token"`
	}
	request(http.MethodPost, provider.PublicURL+"/self-service/login?flow="+loginFlow.ID.String(),
		fmt.Sprintf(`{"method":"password","identifier":%q,"password":%q}`, email, password), "", http.StatusOK, &login)
	require.NotEmpty(t, login.Token)
	type settingsFlow struct {
		ID uuid.UUID
		UI struct {
			Nodes []struct {
				Group      string
				Attributes struct {
					ID   string
					Text struct{ Text string }
				}
			}
		}
	}
	// settings submits each body in turn to one new settings flow and returns the text of the node with the given id.
	settings := func(node string, bodies ...string) string {
		t.Helper()
		var flow settingsFlow
		request(http.MethodGet, provider.PublicURL+"/self-service/settings/api", "", login.Token, http.StatusOK, &flow)
		value := func() string {
			for _, n := range flow.UI.Nodes {
				if n.Attributes.ID == node {
					return n.Attributes.Text.Text
				}
			}
			return ""
		}
		found := value()
		for _, body := range bodies {
			if strings.Contains(body, "%q") {
				body = fmt.Sprintf(body, providerTOTP(t, found))
			}
			request(http.MethodPost, provider.PublicURL+"/self-service/settings?flow="+flow.ID.String(), body, login.Token, http.StatusOK, &flow)
			if v := value(); v != "" {
				found = v
			}
		}
		return found
	}

	settings("totp_secret_key", `{"method":"totp","totp_code":%q}`)
	settle(1, "enabling TOTP notifies")
	settings("", `{"method":"totp","totp_unlink":false}`)
	settle(1, "a settings submission that keeps the factors notifies nobody")
	settings("", `{"method":"lookup_secret","lookup_secret_regenerate":true}`, `{"method":"lookup_secret","lookup_secret_confirm":true}`)
	settle(2, "generating recovery codes notifies")
	codes := settings("lookup_secret_codes", `{"method":"lookup_secret","lookup_secret_regenerate":true}`, `{"method":"lookup_secret","lookup_secret_confirm":true}`)
	settle(3, "regenerating recovery codes notifies")

	// A new sign-in: the password first, then a recovery code as its second step.
	var signIn struct {
		Token string `json:"session_token"`
	}
	request(http.MethodGet, provider.PublicURL+"/self-service/login/api", "", "", http.StatusOK, &loginFlow)
	request(http.MethodPost, provider.PublicURL+"/self-service/login?flow="+loginFlow.ID.String(),
		fmt.Sprintf(`{"method":"password","identifier":%q,"password":%q}`, email, password), "", http.StatusOK, &signIn)
	request(http.MethodGet, provider.PublicURL+"/self-service/login/api?aal=aal2", "", signIn.Token, http.StatusOK, &loginFlow)
	request(http.MethodPost, provider.PublicURL+"/self-service/login?flow="+loginFlow.ID.String(),
		fmt.Sprintf(`{"method":"lookup_secret","lookup_secret":%q}`, strings.Split(codes, ", ")[0]), signIn.Token, http.StatusOK, nil)
	var used int
	require.NoError(t, provider.Owner.QueryRow(ctx, `SELECT count(*) FROM identity_credentials c
 JOIN identity_credential_types t ON t.id=c.identity_credential_type_id AND t.name='lookup_secret',
 jsonb_array_elements(c.config->'recovery_codes') code WHERE c.identity_id=$1 AND code->>'used_at' IS NOT NULL`, member.ID).Scan(&used))
	require.Equal(t, 1, used, "Kratos stored the used recovery code")
	settle(3, "using a recovery code notifies nobody")

	settings("", `{"method":"totp","totp_unlink":true}`)
	settle(4, "disabling TOTP notifies")
	var methods []string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT payload->>'method' FROM audit_entry
 WHERE subject_id=$1 AND initiator_id=$2 AND effective_actor_id=$2 AND initiator_role='system'
 AND category='authentication' AND action='second_factor_changed' AND outcome='completed' ORDER BY created_at)`, f.member, core).Scan(&methods))
	require.Equal(t, []string{"totp", "lookup_secret", "lookup_secret", "totp"}, methods, "each notice carries its method audit (L252)")

	// Core is not reading the capture while the person enables TOTP and disables it again, and while a key is added through
	// the admin API and removed again: each of the four changes is told when Core catches up.
	stopWorker()
	require.ErrorIs(t, <-worker, context.Canceled)
	settings("totp_secret_key", `{"method":"totp","totp_code":%q}`)
	settings("", `{"method":"totp","totp_unlink":true}`)
	keys := func(value string) string {
		return `[{"op":"add","path":"/credentials/webauthn/config/credentials","value":` + value + `}]`
	}
	request(http.MethodPatch, provider.AdminURL+"/admin/identities/"+member.ID.String(), keys(`[{"id":"a2V5","public_key":"cHVibGlj",
 "attestation_type":"none","authenticator":{"aaguid":"AAAAAAAAAAAAAAAAAAAAAA==","sign_count":0,"clone_warning":false},
 "display_name":"fixture key","added_at":"2026-12-29T10:00:00Z","is_passwordless":false}]`), "", http.StatusOK, nil)
	request(http.MethodPatch, provider.AdminURL+"/admin/identities/"+member.ID.String(), keys(`[]`), "", http.StatusOK, nil)
	var pending int
	require.NoError(t, provider.Owner.QueryRow(ctx, `SELECT count(*) FROM kratos_outbox WHERE identity_id=$1 AND credential_type IS NOT NULL`, member.ID).Scan(&pending))
	require.Positive(t, pending, "the changes wait in the capture")
	stopWorker, worker = startWorker()
	settle(8, "a factor added and removed again tells both, for TOTP and for a WebAuthn key")
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT payload->>'method' FROM audit_entry
 WHERE subject_id=$1 AND initiator_id=$2 AND initiator_role='system' AND action='second_factor_changed' ORDER BY created_at,id)`, f.member, core).Scan(&methods))
	require.Equal(t, []string{"totp", "lookup_secret", "lookup_secret", "totp", "totp", "totp", "webauthn", "webauthn"}, methods)
	var stored []string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT credential_types FROM identity_binding WHERE actor_id=$1`, f.member).Scan(&stored))
	require.ElementsMatch(t, []string{"password", "lookup_secret"}, stored, "the binding lists the methods Kratos holds now: of the second factors, the recovery codes")

	// A capture shape upgrade, as this change's deploy installs v2 over v1: the outbox and its ids stay, so after the walk
	// the installation starts, the next change is told past the cursor the binding kept.
	stopWorker()
	require.ErrorIs(t, <-worker, context.Canceled)
	var kept, cursor int64
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT capture_cursor FROM identity_binding WHERE actor_id=$1`, f.member).Scan(&kept))
	_, err = provider.Owner.Exec(ctx, `ALTER TABLE kratos_outbox DROP COLUMN tx, DROP COLUMN credential_type, DROP COLUMN old_created_at,
 DROP COLUMN new_created_at, DROP COLUMN old_keys, DROP COLUMN new_keys;
CREATE OR REPLACE FUNCTION public.capture_identity_change() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    captured_id uuid;
BEGIN
    IF TG_TABLE_NAME = 'identities' THEN
        IF TG_OP = 'DELETE' THEN captured_id := OLD.id; ELSE captured_id := NEW.id; END IF;
    ELSE
        IF TG_OP = 'DELETE' THEN captured_id := OLD.identity_id; ELSE captured_id := NEW.identity_id; END IF;
    END IF;
    INSERT INTO public.kratos_outbox(identity_id, source, op) VALUES (captured_id, TG_TABLE_NAME, TG_OP);
    PERFORM pg_notify('kratos_capture', '');
    RETURN NULL;
END $$`)
	require.NoError(t, err)
	require.NoError(t, provider.Install(ctx))
	stopWorker, worker = startWorker()
	settings("totp_secret_key", `{"method":"totp","totp_code":%q}`)
	settle(9, "the first change after a shape upgrade is told")
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT capture_cursor FROM identity_binding WHERE actor_id=$1`, f.member).Scan(&cursor))
	require.Greater(t, cursor, kept, "the notice ids go on past the cursor kept from before the upgrade")

	stopWorker()
	require.ErrorIs(t, <-worker, context.Canceled)
	assertSecondFactorNoticeSent(t, f.pool, f.store, f.member, notices()[0])
}

func providerTOTP(t *testing.T, secret string) string {
	t.Helper()
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	require.True(t, err == nil, "the provider returned a valid TOTP secret")
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(time.Now().Unix()/30)) //nolint:gosec // The present Unix time is non-negative.
	mac := hmac.New(sha1.New, key)
	_, _ = mac.Write(counter[:])
	digest := mac.Sum(nil)
	offset := digest[len(digest)-1] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(digest[offset:])&0x7fffffff)%1000000)
}
