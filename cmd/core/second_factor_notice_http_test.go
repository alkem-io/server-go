package main

import (
	"crypto/hmac"
	"crypto/sha1" // #nosec G505 -- the pinned provider's TOTP fixture uses HMAC-SHA1.
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/testkit"
)

func TestSecondFactorHookAdmission(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	provider, unconfirmed, nonUser := uuid.New(), uuid.New(), uuid.New()
	_, err := f.pool.Exec(t.Context(), `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2,'bound',now()),($3,'kratos',$4,'unconfirmed',now()),($5,'kratos',$6,'bound',now())`,
		f.member, provider.String(), f.outsider, unconfirmed.String(), f.space, nonUser.String())
	require.NoError(t, err)
	core, logs := observer.New(zap.WarnLevel)
	router := internalRouter(f.store, zap.New(core))
	body := func(id uuid.UUID) string { return fmt.Sprintf(`{"identity_id":%q}`, id) }
	valid, trigger := body(provider), uuid.NewString()
	for _, tc := range []struct {
		name, method, trigger, body string
		code                        int
		skipped                     bool
	}{
		{"WebAuthn", "webauthn", uuid.NewString(), valid, http.StatusNoContent, false},
		{"RecoveryCodes", "lookup_secret", uuid.NewString(), valid, http.StatusNoContent, false},
		{"UnknownMethod", "passkey", trigger, valid, http.StatusBadRequest, false},
		{"MissingTrigger", "totp", "", valid, http.StatusBadRequest, false},
		{"MalformedTrigger", "totp", "bad", valid, http.StatusBadRequest, false},
		{"ZeroTrigger", "totp", uuid.Nil.String(), valid, http.StatusBadRequest, false},
		{"MalformedBody", "totp", trigger, "{", http.StatusBadRequest, false},
		{"OversizedBody", "totp", trigger, valid + strings.Repeat(" ", 4096), http.StatusBadRequest, false},
		{"MissingIdentity", "totp", trigger, "{}", http.StatusBadRequest, false},
		{"UnknownIdentity", "totp", trigger, body(uuid.New()), http.StatusNoContent, true},
		{"UnconfirmedBinding", "totp", trigger, body(unconfirmed), http.StatusNoContent, true},
		{"NonUserBinding", "totp", trigger, body(nonUser), http.StatusNoContent, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counts := func() (audits, facts, factorFacts int) {
				t.Helper()
				require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT
 (SELECT count(*) FROM audit_entry), (SELECT count(*) FROM outbox),
 (SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind='identity.second_factor_changed.v1')`, f.member).
					Scan(&audits, &facts, &factorFacts))
				return audits, facts, factorFacts
			}
			beforeAudits, beforeFacts, beforeFactorFacts := counts()
			logs.TakeAll()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
				"/internal/kratos/second-factor-changed?method="+tc.method, strings.NewReader(tc.body))
			req.Header.Set("Ory-Webhook-Trigger-ID", tc.trigger)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			require.Equal(t, tc.code, rec.Code)
			afterAudits, afterFacts, afterFactorFacts := counts()
			if tc.code == http.StatusBadRequest || tc.skipped {
				require.Equal(t, beforeAudits, afterAudits)
				require.Equal(t, beforeFacts, afterFacts)
				if tc.skipped {
					require.Equal(t, 1, logs.FilterMessage("Kratos factor change ignored without a live user binding").Len())
				}
				return
			}
			require.Equal(t, beforeAudits+1, afterAudits)
			require.Equal(t, beforeFacts+1, afterFacts)
			require.Equal(t, beforeFactorFacts+1, afterFactorFacts)
			var method string
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT payload->>'method' FROM audit_entry
 WHERE subject_id=$1 AND correlation_id=$2 AND action='second_factor_changed'`, f.member, uuid.MustParse(tc.trigger)).Scan(&method))
			require.Equal(t, tc.method, method)
		})
	}
}

func TestSelfServiceFactorNoticeThroughKratos(t *testing.T) {
	// Serial: starts its own service containers.
	f := newDocumentFixture(t)
	hooks := make(chan string, 4)
	internal := internalRouter(f.store, zap.NewNop())
	hookServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internal.ServeHTTP(w, r)
		if trigger := r.Header.Get("Ory-Webhook-Trigger-ID"); trigger != "" && r.URL.Query().Get("method") == "totp" {
			hooks <- trigger
		}
	}))
	t.Cleanup(hookServer.Close)
	provider := testkit.KratosCaptureWithFactorHook(t, hookServer.URL)
	const email, password = "factor-setting@example.test", "synthetic settings password"
	request := func(method, path, body, session, trigger string, want int, output any) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Session-Token", session)
		if trigger != "" {
			req.Header.Set("Ory-Webhook-Trigger-ID", trigger)
		}
		res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		require.NoError(t, err)
		defer func() { require.NoError(t, res.Body.Close()) }()
		require.Equal(t, want, res.StatusCode)
		if output != nil {
			require.NoError(t, json.NewDecoder(res.Body).Decode(output))
		}
	}
	var member struct{ ID uuid.UUID }
	request(http.MethodPost, provider.AdminURL+"/admin/identities", fmt.Sprintf(`{"schema_id":"default",
 "traits":{"email":%q,"accepted_terms":true,"name":{"first":"Notice","last":"Fixture"}},
 "credentials":{"password":{"config":{"password":%q}}},
 "verifiable_addresses":[{"value":%q,"via":"email","verified":true,"status":"completed"}]}`, email, password, email), "", "", http.StatusCreated, &member)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2,'bound',now())`, f.member, member.ID.String())
	require.NoError(t, err)
	var loginFlow struct{ ID uuid.UUID }
	request(http.MethodGet, provider.PublicURL+"/self-service/login/api", "", "", "", http.StatusOK, &loginFlow)
	var login struct {
		Token string `json:"session_token"`
	}
	request(http.MethodPost, provider.PublicURL+"/self-service/login?flow="+loginFlow.ID.String(),
		fmt.Sprintf(`{"method":"password","identifier":%q,"password":%q}`, email, password), "", "", http.StatusOK, &login)
	require.NotEmpty(t, login.Token)
	var settings struct {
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
	request(http.MethodGet, provider.PublicURL+"/self-service/settings/api", "", login.Token, "", http.StatusOK, &settings)
	var secret string
	for _, node := range settings.UI.Nodes {
		if node.Group == "totp" && node.Attributes.ID == "totp_secret_key" {
			secret = node.Attributes.Text.Text
		}
	}
	require.True(t, secret != "", "the flow exposes a TOTP enrollment secret to its owner")
	settingsURL := provider.PublicURL + "/self-service/settings?flow=" + settings.ID.String()
	request(http.MethodPost, settingsURL, `{"method":"totp","totp_code":"not-a-code"}`, login.Token, "", http.StatusBadRequest, nil)
	request(http.MethodPost, settingsURL, fmt.Sprintf(`{"method":"totp","totp_code":%q}`, providerTOTP(t, secret)),
		login.Token, "", http.StatusOK, nil)
	waitHook := func() string {
		t.Helper()
		select {
		case trigger := <-hooks:
			return trigger
		case <-time.After(5 * time.Second):
			t.Fatal("provider did not call Core's settings hook")
			return ""
		}
	}
	first := waitHook()
	callback := hookServer.URL + "/internal/kratos/second-factor-changed?method=totp"
	body := fmt.Sprintf(`{"identity_id":%q}`, member.ID)
	request(http.MethodPost, callback, body, "", first, http.StatusNoContent, nil)
	require.Equal(t, first, waitHook())
	var observed time.Time
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (payload->>'capture_position')::timestamptz
 FROM outbox WHERE kind='identity.second_factor_changed.v1' AND aggregate_id=$1`, f.member).Scan(&observed))
	assertSecondFactorNoticeSent(t, f.pool, f.store, f.member, observed)

	// Kratos also calls the settings hook for a successful TOTP submission that keeps the enrolled factor.
	request(http.MethodPost, settingsURL, `{"method":"totp","totp_unlink":false}`, login.Token, "", http.StatusOK, nil)
	noChange := waitHook()
	require.NotEqual(t, first, noChange)
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (payload->>'capture_position')::timestamptz
 FROM outbox WHERE kind='identity.second_factor_changed.v1' AND aggregate_id=$1
 ORDER BY id DESC LIMIT 1`, f.member).Scan(&observed))
	assertSecondFactorNoticeSent(t, f.pool, f.store, f.member, observed)

	request(http.MethodPost, settingsURL, `{"totp_unlink":true}`, login.Token, "", http.StatusOK, nil)
	second := waitHook()
	require.NotEqual(t, first, second)
	require.NotEqual(t, noChange, second)
	var methods []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT ARRAY(SELECT payload->>'method' FROM audit_entry
 WHERE subject_id=$1 AND initiator_id=$1 AND effective_actor_id=$1 AND initiator_role='self'
 AND category='authentication' AND action='second_factor_changed' AND outcome='completed')`, f.member).Scan(&methods))
	require.Equal(t, []string{"totp", "totp", "totp"}, methods)
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (payload->>'capture_position')::timestamptz
 FROM outbox WHERE kind='identity.second_factor_changed.v1' AND aggregate_id=$1
 ORDER BY id DESC LIMIT 1`, f.member).Scan(&observed))
	assertSecondFactorNoticeSent(t, f.pool, f.store, f.member, observed)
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
