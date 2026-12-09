package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNotificationProviderConfigurationRefusesInvalidEnvironment(t *testing.T) {
	spacesCoreEnvironment(t)
	t.Setenv("EMAIL_SMTP_HOST", "")
	t.Setenv("APNS_KEY_BASE64", "")
	t.Setenv("FCM_SERVICE_ACCOUNT_BASE64", "")
	t.Setenv("VAPID_PRIVATE_KEY", "")
	for _, test := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"SMTP", map[string]string{"EMAIL_SMTP_HOST": "mail.example.test", "EMAIL_SMTP_PORT": "invalid"}, "EMAIL_SMTP_PORT"},
		{"APNs invalid encoding", map[string]string{"APNS_KEY_BASE64": "!"}, "must encode the APNs signing key"},
		{"APNs missing topic", map[string]string{"APNS_KEY_BASE64": "dGVzdA==", "APNS_BUNDLE_ID": ""}, "APNS_BUNDLE_ID"},
		{"APNs wrong environment", map[string]string{
			"APNS_KEY_BASE64": "dGVzdA==", "APNS_BUNDLE_ID": "example.test", "APNS_TEAM_ID": "fixture", "APNS_KEY_ID": "fixture",
			"APNS_ENVIRONMENT": "unexpected",
		}, "APNS_ENVIRONMENT"},
		{"FCM missing project", map[string]string{"FCM_SERVICE_ACCOUNT_BASE64": "dGVzdA==", "FCM_PROJECT_ID": ""}, "FCM_PROJECT_ID"},
	} {
		t.Run(test.name, func(t *testing.T) {
			for key, value := range test.env {
				t.Setenv(key, value)
			}
			_, err := LoadCore()
			require.ErrorContains(t, err, test.want)
		})
	}
}
func TestNotificationProvidersLoadOnlyInCore(t *testing.T) {
	spacesCoreEnvironment(t)
	t.Setenv("EMAIL_SMTP_HOST", "mail.example.test")
	t.Setenv("EMAIL_SMTP_PORT", "2587")
	t.Setenv("EMAIL_FROM", "notifications@example.test")
	t.Setenv("NOTIFICATIONS_ORGANIZATION_INVITATION_SUPPORT_EMAIL", "support@example.test")
	t.Setenv("APNS_KEY_BASE64", "dGVzdA==")
	t.Setenv("APNS_BUNDLE_ID", "example.test")
	t.Setenv("APNS_TEAM_ID", "fixture")
	t.Setenv("APNS_KEY_ID", "fixture")
	t.Setenv("APNS_ENVIRONMENT", "production")
	t.Setenv("FCM_SERVICE_ACCOUNT_BASE64", "e30=")
	t.Setenv("FCM_PROJECT_ID", "fixture")
	cfg, err := LoadCore()
	require.NoError(t, err)
	require.Equal(t, "mail.example.test:2587", cfg.Notifications.SMTP.Address)
	require.Equal(t, "support@example.test", cfg.Notifications.SupportEmail)
	require.Equal(t, "https://api.push.apple.com", cfg.Notifications.APNs.Endpoint)
	require.Equal(t, []byte("{}"), cfg.Notifications.FCM.ServiceAccount)

	require.NoError(t, os.Unsetenv("APNS_ENVIRONMENT"))
	cfg, err = LoadCore()
	require.NoError(t, err)
	require.Equal(t, "https://api.sandbox.push.apple.com", cfg.Notifications.APNs.Endpoint)

	t.Setenv("EMAIL_SMTP_PORT", "invalid")
	setFileServeEnv(t)
	_, err = LoadFile()
	require.NoError(t, err)
}

func TestNotificationSupportDeploymentSetting(t *testing.T) {
	spacesCoreEnvironment(t)
	path := filepath.Join(t.TempDir(), "alkemio.yml")
	t.Setenv("ALKEMIO_CONFIG_PATH", path)
	require.NoError(t, os.Unsetenv("NOTIFICATIONS_ORGANIZATION_INVITATION_SUPPORT_EMAIL"))
	for _, example := range []struct {
		settings, wantErr string
	}{
		{"    inbox: {days: 0}", "days and cap must be positive"},
		{"    organization_invitations: {support_email: [bad]}", "!!seq into string"},
		{"    inbox: {days: 7, cap: 25}\n    organization_invitations: {support_email: support@example.test}", ""},
	} {
		require.NoError(t, os.WriteFile(path, []byte("core:\n  notifications:\n"+example.settings+"\n"), 0600))
		inputs, err := OpenInputs("core")
		require.NoError(t, err)
		inbox, err := inputs.Inbox()
		if example.wantErr != "" {
			require.ErrorContains(t, err, example.wantErr)
			require.Empty(t, inbox)
			_, err = LoadCore()
			require.ErrorContains(t, err, example.wantErr)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, Inbox{Days: 7, Cap: 25}, inbox)
		cfg, err := LoadCore()
		require.NoError(t, err)
		require.Equal(t, "support@example.test", cfg.Notifications.SupportEmail)
		t.Setenv("NOTIFICATIONS_ORGANIZATION_INVITATION_SUPPORT_EMAIL", "")
		cfg, err = LoadCore()
		require.NoError(t, err)
		require.Empty(t, cfg.Notifications.SupportEmail)
	}
}
