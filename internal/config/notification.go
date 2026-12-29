package config

import (
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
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
	// Apps are the native push apps a registration may name (push_apps, #264); a registration without one uses APNs/FCM
	// above. Two bundles under two Apple teams and environments are served at once.
	Apps map[string]PushApp
	// PushTypes are the push types the Alkemio app, a native registration without an app id, takes (push_types, #455);
	// without the setting it takes what it took before.
	PushTypes []string
}

// PushApp is one configured native push app, keyed by its id: an APNs app with its own topic, environment and team key
// (a voip app carries PushKit pushes only), or an FCM app on the deployment's FCM project.
type PushApp struct {
	Transport   string `yaml:"transport" json:"transport"`
	Topic       string `yaml:"topic" json:"topic"`
	Environment string `yaml:"environment" json:"environment"`
	VoIP        bool   `yaml:"voip" json:"voip"`
	TeamID      string `yaml:"team_id" json:"team_id"`
	KeyID       string `yaml:"key_id" json:"key_id"`
	KeyBase64   string `yaml:"key_base64" json:"key_base64"`
	Endpoint    string `yaml:"-" json:"-"`
	Key         []byte `yaml:"-" json:"-"`
	// PushTypes are the push types the app takes (message, activity, call; #455); without a list, what it took before.
	PushTypes []string `yaml:"push_types" json:"push_types"`
}

// apnsHosts are Apple's two push hosts, a closed set: a token minted for one environment is refused by the other.
var apnsHosts = map[string]string{"sandbox": "https://api.sandbox.push.apple.com", "production": "https://api.push.apple.com"}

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
	if err := providers.loadPushApps(inputs); err != nil {
		return providers, err
	}
	providers.PushTypes = inputs.List("PUSH_TYPES", nil)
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
	if p.APNs.Endpoint = apnsHosts[environment]; p.APNs.Endpoint == "" {
		return logging.Diagnostic("APNS_ENVIRONMENT must be sandbox or production")
	}
	return nil
}

// admit checks that the app can be sent for and resolves an APNs app's key and host.
func (app *PushApp) admit(id string) error {
	switch app.Transport {
	case "fcm":
		if app.Topic != "" || app.Environment != "" || app.VoIP || app.TeamID != "" || app.KeyID != "" || app.KeyBase64 != "" {
			return logging.Diagnostic("push_apps " + id + ": an FCM app takes only its transport")
		}
	case "apns":
		var err error
		app.Key, err = base64.StdEncoding.DecodeString(app.KeyBase64)
		app.Endpoint = apnsHosts[app.Environment]
		if err != nil || len(app.Key) == 0 || app.Endpoint == "" || app.Topic == "" || app.TeamID == "" || app.KeyID == "" {
			return logging.Diagnostic("push_apps " + id + ": an APNs app needs topic, environment sandbox or production, team_id, key_id and a base64 key_base64")
		}
	default:
		return logging.Diagnostic("push_apps " + id + ": transport must be apns or fcm")
	}
	return nil
}

// AppTransports is each configured push app's transport, the one a registration naming the app must use.
func (p NotificationProviders) AppTransports() map[string]string {
	transports := make(map[string]string, len(p.Apps))
	for id, app := range p.Apps {
		transports[id] = app.Transport
	}
	return transports
}

// loadPushApps reads push_apps, or PUSH_APPS (one JSON object of the same apps) in its place, and refuses an app it
// cannot send for.
func (p *NotificationProviders) loadPushApps(inputs *Inputs) error {
	if raw, set := os.LookupEnv("PUSH_APPS"); set {
		if err := json.Unmarshal([]byte(raw), &p.Apps); err != nil {
			return logging.Diagnostic("PUSH_APPS must be a JSON object of push apps by id")
		}
	} else if inputs.YAML("push_apps", &p.Apps); inputs.Err() != nil {
		return inputs.Err()
	}
	for id, app := range p.Apps {
		if err := app.admit(id); err != nil {
			return err
		}
		p.Apps[id] = app
	}
	return nil
}
