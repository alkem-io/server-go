package identity

import _ "embed"

//go:embed kratos-v26.2.0.json
var kratosCaptureShapeJSON string

func KratosCaptureShapeJSON() string { return kratosCaptureShapeJSON }

type CaptureShape struct {
	Version             string          `json:"shape_version"`
	ProviderVersion     string          `json:"provider_version"`
	Image               string          `json:"provider_image"`
	Schema              string          `json:"schema"`
	NotificationChannel string          `json:"notification_channel"`
	Function            string          `json:"function"`
	Sources             []CaptureSource `json:"sources"`
	Outbox              CaptureTable    `json:"outbox"`
	State               CaptureTable    `json:"state"`
}

type CaptureSource struct {
	Table          string   `json:"table"`
	IdentityColumn string   `json:"identity_column"`
	IdentityType   string   `json:"identity_type"`
	Trigger        string   `json:"trigger"`
	Timing         string   `json:"timing"`
	Events         []string `json:"events"`
	Level          string   `json:"level"`
	Enabled        bool     `json:"enabled"`
}

type CaptureTable struct {
	Table string `json:"table"`
}
