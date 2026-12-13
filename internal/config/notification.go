package config

import (
	"encoding/base64"
	"net"
	"strconv"

	"github.com/alkem-io/server-go/internal/logging"
)

type NotificationProviders struct {
	Disabled     bool // NOTIFICATIONS_DISABLED: no notification is created or delivered
	SupportEmail string

	SMTP struct {
		Address, From, Username, Password string
	}
	WebPush struct{ Subject, PrivateKey string }
	APNs    struct {
		Endpoint, Topic, Team, KeyID string
		Key                          []byte
	}
	FCM struct {
		Project        string
		ServiceAccount []byte
	}
}

func loadNotificationProviders(inputs *Inputs) (NotificationProviders, error) {
	var providers NotificationProviders
	providers.Disabled = inputs.Bool("NOTIFICATIONS_DISABLED")
	if host := inputs.Get("EMAIL_SMTP_HOST"); host != "" {
		port, err := strconv.ParseUint(inputs.Get("EMAIL_SMTP_PORT"), 10, 16)
		if err != nil || port == 0 || inputs.Get("EMAIL_FROM") == "" {
			return providers, logging.Diagnostic("EMAIL_SMTP_PORT and EMAIL_FROM are required for SMTP")
		}
		providers.SMTP.Address = net.JoinHostPort(host, strconv.FormatUint(port, 10))
		providers.SMTP.From = inputs.Get("EMAIL_FROM")
		providers.SMTP.Username, providers.SMTP.Password = inputs.Get("EMAIL_SMTP_USER"), inputs.Get("EMAIL_SMTP_PASSWORD")
	}
	providers.WebPush.Subject, providers.WebPush.PrivateKey = inputs.Get("VAPID_SUBJECT"), inputs.Get("VAPID_PRIVATE_KEY")
	if key := inputs.Get("APNS_KEY_BASE64"); key != "" {
		if err := providers.loadAPNs(inputs, key); err != nil {
			return providers, err
		}
	}
	if key := inputs.Get("FCM_SERVICE_ACCOUNT_BASE64"); key != "" {
		var err error
		providers.FCM.ServiceAccount, err = base64.StdEncoding.DecodeString(key)
		providers.FCM.Project = inputs.Get("FCM_PROJECT_ID")
		if err != nil || providers.FCM.Project == "" {
			return providers, logging.Diagnostic("FCM_PROJECT_ID and a base64 FCM_SERVICE_ACCOUNT_BASE64 are required for FCM")
		}
	}
	return providers, nil
}

func (p *NotificationProviders) loadAPNs(inputs *Inputs, key string) error {
	var err error
	p.APNs.Key, err = base64.StdEncoding.DecodeString(key)
	if err != nil {
		return logging.Diagnostic("APNS_KEY_BASE64 must encode the APNs signing key")
	}
	p.APNs.Topic, p.APNs.Team, p.APNs.KeyID = inputs.Get("APNS_BUNDLE_ID"), inputs.Get("APNS_TEAM_ID"), inputs.Get("APNS_KEY_ID")
	if p.APNs.Topic == "" || p.APNs.Team == "" || p.APNs.KeyID == "" {
		return logging.Diagnostic("APNS_BUNDLE_ID, APNS_TEAM_ID and APNS_KEY_ID are required for APNs")
	}
	environment, configured := inputs.Lookup("APNS_ENVIRONMENT")
	if !configured {
		environment = "sandbox"
	}
	switch environment {
	case "sandbox":
		p.APNs.Endpoint = "https://api.sandbox.push.apple.com"
	case "production":
		p.APNs.Endpoint = "https://api.push.apple.com"
	default:
		return logging.Diagnostic("APNS_ENVIRONMENT must be sandbox or production")
	}
	return nil
}
