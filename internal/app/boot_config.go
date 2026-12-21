package app

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
)

type ConfigReader interface {
	Config(context.Context) (*ConfigDocument, error)
}

type ConfigOptions struct {
	Authentication ConfigAuthentication
	Matrix         ConfigMatrix
	Telemetry      json.RawMessage
	AuthProviders  []string
	Links          json.RawMessage
	Geo            json.RawMessage
	VAPIDPublicKey *string
	Versions       json.RawMessage
}

type ConfigDocument struct {
	EntitlementCatalog         json.RawMessage          `json:"entitlementCatalog"`
	Authentication             ConfigAuthentication     `json:"authentication"`
	Matrix                     ConfigMatrix             `json:"matrix"`
	Telemetry                  json.RawMessage          `json:"telemetry"`
	Pointers                   ConfigPointers           `json:"pointers"`
	VisualConstraints          []json.RawMessage        `json:"visualConstraints"`
	ActivityKinds              []ConfigActivityKind     `json:"activityKinds"`
	PlatformID                 uuid.UUID                `json:"platformId"`
	Languages                  []string                 `json:"languages"`
	DefaultLanguage            string                   `json:"defaultLanguage"`
	AuthProviders              []string                 `json:"authProviders"`
	Features                   json.RawMessage          `json:"features"`
	Links                      json.RawMessage          `json:"links"`
	IframeAllowlist            []string                 `json:"iframeAllowlist"`
	Logo                       string                   `json:"logo"`
	NotificationEmailBlacklist []string                 `json:"-"`
	Geo                        json.RawMessage          `json:"geo"`
	VAPIDPublicKey             *string                  `json:"vapidPublicKey"`
	Versions                   json.RawMessage          `json:"versions"`
	Storage                    ConfigStorageLimits      `json:"storage"`
	AIEngines                  []ConfigAIEngine         `json:"aiEngines"`
	AssistantCapabilities      []ConfigCapability       `json:"assistantCapabilities"`
	NotificationKinds          []ConfigNotificationKind `json:"notificationKinds"`
}

type ConfigAuthentication struct {
	KratosPublicURL string `json:"kratosPublicUrl"`
	Issuer          string `json:"issuer,omitempty"`
}
type ConfigMatrix struct {
	HomeserverURL  string `json:"homeserverUrl"`
	ServerName     string `json:"serverName"`
	SessionBaseURL string `json:"sessionBaseUrl"`
}
type ConfigPointers struct {
	ForumSpace                 *uuid.UUID `json:"forumSpace"`
	ReleasesCategory           *uuid.UUID `json:"releasesCategory"`
	GuidanceVirtualContributor *uuid.UUID `json:"guidanceVirtualContributor"`
	Licensing                  uuid.UUID  `json:"licensing"`
}
type ConfigActivityKind struct {
	Type          string          `json:"type"`
	PayloadSchema json.RawMessage `json:"payloadSchema"`
}
type ConfigLink struct {
	Key string `json:"key"`
	URL string `json:"url"`
}
type ConfigStorageLimits struct {
	MaxFileSize int64    `json:"maxFileSize"`
	AllowedMime []string `json:"allowedMime"`
}

type ConfigAIEngine struct {
	Name                                  string          `json:"name"`
	DisplayName                           string          `json:"displayName"`
	Enabled                               bool            `json:"enabled"`
	Capabilities                          json.RawMessage `json:"capabilities"`
	IsExternal                            *bool           `json:"isExternal"`
	IsUsingOpenWeightsModel               *bool           `json:"isUsingOpenWeightsModel"`
	IsInteractionDataUsedForTraining      *bool           `json:"isInteractionDataUsedForTraining"`
	AreAnswersRestrictedToBodyOfKnowledge *string         `json:"areAnswersRestrictedToBodyOfKnowledge"`
	CanAccessWebWhenAnswering             *bool           `json:"canAccessWebWhenAnswering"`
	HostingLocation                       *string         `json:"hostingLocation"`
	AdditionalTechnicalDetails            *string         `json:"additionalTechnicalDetails"`
}

type ConfigCapability struct {
	Name        string  `json:"name"`
	DisplayName string  `json:"displayName"`
	Description *string `json:"description"`
	Kind        string  `json:"kind"`
}

type ConfigNotificationKind struct {
	PayloadSchema json.RawMessage     `json:"payloadSchema"`
	Debounce      NotificationTimings `json:"debounce"`
	Type          string              `json:"type"`
	Category      string              `json:"category"`
	Channels      []string            `json:"channels"`
	Defaults      json.RawMessage     `json:"defaults"`
	Locked        []string            `json:"locked"`
}

type NotificationTimings map[string]NotificationTiming

type NotificationTiming struct {
	Mode  string `json:"mode,omitempty"`
	Quiet int32  `json:"quiet"`
	Max   int32  `json:"max"`
}

func requiredConfigStrings(name string, values []string) error {
	if values == nil {
		return fmt.Errorf("config: %s is missing", name)
	}
	for _, value := range values {
		if value == "" {
			return fmt.Errorf("config: %s contains an empty or null value", name)
		}
	}
	return nil
}
