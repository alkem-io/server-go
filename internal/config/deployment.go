package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
	"go.yaml.in/yaml/v4"

	"github.com/alkem-io/server-go/internal/logging"
)

type Inputs struct {
	file    string
	values  map[string]yaml.Node
	err     error
	unknown *UnknownSettings
	Shared  Shared
}

// UnknownSettings are the keys a service section of the deployment file names that the service does not read, for
// example settings an upgrade removed. They are ignored; the service logs them once as a warning (Log), so a leftover
// setting never stops a start. A required setting that is missing still fails.
type UnknownSettings struct {
	File    string
	Service string
	Keys    []string
}

// Log reports the ignored settings once; it does nothing for nil.
func (u *UnknownSettings) Log(logger *zap.Logger) {
	if u != nil {
		logger.Warn("unknown deployment settings are ignored", zap.String("file", u.File), zap.String("service", u.Service), zap.Strings("keys", u.Keys))
	}
}

// UnknownSettings returns the ignored keys of the service section, or nil when there are none.
func (i *Inputs) UnknownSettings() *UnknownSettings { return i.unknown }

type Shared struct {
	PlatformTimezone string        `yaml:"platform_timezone"`
	DocumentDraftTTL time.Duration `yaml:"document_draft_ttl"`
	FileCache        struct {
		ReconcileInterval time.Duration `yaml:"reconcile_interval"`
	} `yaml:"file_cache"`
}

func defaultShared() Shared {
	var settings Shared
	settings.PlatformTimezone = "Europe/Amsterdam"
	settings.DocumentDraftTTL = 7 * 24 * time.Hour
	settings.FileCache.ReconcileInterval = 5 * time.Minute
	return settings
}

func OpenInputs(service string) (*Inputs, error) {
	inputs := &Inputs{file: os.Getenv("ALKEMIO_CONFIG_PATH"), Shared: defaultShared()}
	if inputs.file != "" {
		if err := inputs.read(service); err != nil {
			return nil, err
		}
	}
	if value, present := os.LookupEnv("FILE_CACHE_RECONCILE_INTERVAL"); present {
		interval, err := time.ParseDuration(value)
		if err != nil || interval <= 0 {
			return nil, logging.Diagnostic("FILE_CACHE_RECONCILE_INTERVAL must be a positive duration")
		}
		inputs.Shared.FileCache.ReconcileInterval = interval
	}
	if inputs.Shared.FileCache.ReconcileInterval <= 0 {
		return nil, logging.Diagnostic("shared.file_cache.reconcile_interval must be a positive duration")
	}
	if inputs.Shared.DocumentDraftTTL < time.Microsecond {
		return nil, logging.Diagnostic("shared.document_draft_ttl must be at least one microsecond")
	}
	return inputs, nil
}

// These are the YAML keys owned by each service, including options whose adapters are disabled.
var serviceSettings = map[string][]string{
	"core": strings.Fields(`
		apns_bundle_id apns_environment apns_key_base64 apns_key_id apns_team_id
		alkemio_web_client_id auth_ory_kratos_admin_base_url_server auth_ory_kratos_public_base_url_server
		bearer_aud_allow_list bootstrap bootstrap_extra_users_config capability_consumer_backoff
		collab_edit_url collab_public_base_url collab_session_key_id collab_session_ttl core_internal_address cors_allowed_origins
		database_pool_max database_pool_max_idle database_pool_max_lifetime database_pool_min database_url
		db_transaction_timeout default_flow_states dev_mode documents element_web_public_url
		email_from email_smtp_host email_smtp_password email_smtp_port email_smtp_user
		elastic_index_activity_name elastic_tls_ca_cert_path elasticsearch_api_key elasticsearch_url
		enable_non_interactive_login environment fcm_project_id fcm_service_account_base64 file_internal_url file_storage_config
		geoapify_api_key geoapify_enabled geoapify_geocode_rest_endpoint
		hydra_admin_url hydra_issuer_url hydra_jwks_url identity identity_capture_poll_interval identity_enabled
		kratos_oidc_enabled_providers kratos_public_base_url kratos_session_cookie_name logging matrix
		matrix_homeserver_url matrix_livekit_service_url matrix_max_request_bytes matrix_server_name matrix_sync_db_slots matrix_sync_max_wait
		matrix_sync_token_key matrix_turn_uris matrix_turn_shared_secret nats_url non_interactive_login_signing_key
		non_interactive_login_token_ttl_s notifications oidc_http_timeout oidc_issuer oidc_refresh_leeway_s
		oidc_session_cookie_absolute_ttl_s oidc_session_cookie_domain oidc_session_cookie_idle_ttl_s
		oidc_session_cookie_name oidc_session_cookie_secure oidc_web_redirect_uri platform_domain port
		pre_auth_cookie_signing_key public public_base_url public_config redis_host redis_port session_signing_key
		sweeper_interval_s synapse_oidc_client_secret synapse_public_url trusted_proxy_cidrs trusted_proxy_max_hops
		vapid_private_key vapid_subject
	`),
	"file": strings.Fields(`
		cache collab_internal_url contribution_window core_internal_url database_url db_transaction_timeout file_cache_bytes
		file_cache_dir file_internal_address file_port file_replica_interval file_upload_stall_timeout logging
		image_pixel_budget vips_pipe_read_limit vips_scratch_dir vips_stream_disc_threshold
		wopi_base_url wopi_callback_url wopi_collabora_url wopi_frontend_origin
		wopi_proof_validation wopi_token_secret
		trust_gateway_api_key trust_gateway_auth_disabled trust_gateway_base_url trust_gateway_client_id
		trust_gateway_client_secret trust_gateway_csc_api trust_gateway_default_conformance trust_gateway_env
		trust_gateway_listen trust_gateway_mode trust_gateway_public_base_url trust_gateway_redirect_uri
		trust_gateway_return_url trust_gateway_session_ttl trust_gateway_tsa_auth trust_gateway_tsa_policy
		trust_gateway_tsa_url trust_gateway_upstream_base_url
	`),
	"collaboration": strings.Fields(`
		auth_mode auth_service_url auth_token_header authz_mode checkpoint_store contribution_window_seconds
		database_url db_transaction_timeout file_service_url hub_mode idle_release_seconds logging
		max_doc_bytes memo_markdown_addr metadata_store nats_url port
		redis_url save_debounce_millis
	`),
}

func (i *Inputs) read(service string) error {
	file, err := os.Open(i.file) //nolint:gosec // operator-selected deployment configuration
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	var sections struct {
		Shared        yaml.Node `yaml:"shared"`
		Core          yaml.Node `yaml:"core"`
		File          yaml.Node `yaml:"file"`
		Collaboration yaml.Node `yaml:"collaboration"`
	}
	decoder := yaml.NewDecoder(file)
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		return logging.Diagnostic("parse deployment YAML").Annotate(fmt.Errorf("%s: %w", i.file, err))
	}
	if err := decoder.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return logging.Diagnostic("expected one deployment YAML document").Annotate(fmt.Errorf("%s: expected one YAML document", i.file))
	}
	if err := decodeYAML(*document.Content[0], &sections); err != nil {
		return logging.Diagnostic("decode deployment YAML").Annotate(fmt.Errorf("%s: %w", i.file, err))
	}
	if sections.Shared.Kind != 0 {
		if err := checkNulls(&sections.Shared, "shared"); err != nil {
			return err
		}
		i.err = decodeYAML(sections.Shared, &i.Shared)
	}
	selected := map[string]yaml.Node{"core": sections.Core, "file": sections.File, "collaboration": sections.Collaboration}[service]
	if i.err == nil && selected.Kind != 0 {
		if err := checkNulls(&selected, service); err != nil {
			return err
		}
		i.err = decodeYAML(selected, &i.values)
	}
	if i.err != nil {
		return logging.Diagnostic("decode service deployment settings").Annotate(fmt.Errorf("%s: %w", i.file, i.err))
	}
	var unknown []string
	for key := range i.values {
		if !slices.Contains(serviceSettings[service], key) {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) != 0 {
		slices.Sort(unknown)
		i.unknown = &UnknownSettings{File: i.file, Service: service, Keys: unknown}
	}
	return nil
}

func checkNulls(node *yaml.Node, path string) error {
	switch node.Kind {
	case yaml.MappingNode:
		for index := 0; index < len(node.Content); index += 2 {
			if err := checkNulls(node.Content[index+1], path+"."+node.Content[index].Value); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if err := checkNulls(item, path+"[]"); err != nil {
				return err
			}
		}
	case yaml.ScalarNode:
		if node.Tag == "!!null" {
			switch path {
			case "core.public.telemetry", "core.public.geo", "core.public.versions", "core.public.vapid_public_key", "core.bootstrap.storage_targets[].bucket":
			default:
				return logging.Diagnostic("deployment setting must have a value").Annotate(fmt.Errorf("%s must have a value", path))
			}
		}
	}
	return nil
}

func decodeYAML(node yaml.Node, target any) error {
	if node.Kind != yaml.MappingNode {
		return logging.Diagnostic("expected a YAML mapping")
	}
	var data any
	if err := node.Decode(&data); err != nil {
		return err
	}
	raw, err := yaml.Marshal(data)
	if err != nil {
		return err
	}
	decoder := yaml.NewDecoder(strings.NewReader(string(raw)))
	decoder.KnownFields(true)
	return decoder.Decode(target)
}

func (i *Inputs) YAML(key string, target any) {
	node, ok := i.values[key]
	if ok && i.err == nil {
		if err := decodeYAML(node, target); err != nil {
			i.err = logging.Diagnostic("invalid deployment section " + key).Annotate(fmt.Errorf("%s.%s: %w", i.file, key, err))
		}
	}
}

func (i *Inputs) Lookup(key string) (string, bool) {
	name := strings.ToLower(key)
	node, exists := i.values[name]
	if env, set := os.LookupEnv(key); set {
		return env, true
	}
	if !exists {
		return "", false
	}
	if node.Kind == yaml.ScalarNode {
		return node.Value, true
	}
	if node.Kind == yaml.SequenceNode {
		var values []string
		if err := node.Decode(&values); err == nil {
			if len(values) == 0 {
				return "[]", true
			}
			return strings.Join(values, ","), true
		}
	}
	i.invalid(key, "must be a scalar or sequence")
	return "", true
}

func (i *Inputs) Get(key string) string { return i.String(key, "") }

func (i *Inputs) String(key, fallback string) string {
	if value, ok := i.Lookup(key); ok {
		return value
	}
	return fallback
}

func (i *Inputs) Int(key string, fallback int) int {
	value, ok := i.Lookup(key)
	if !ok {
		return fallback
	}
	result, err := strconv.Atoi(value)
	if err != nil {
		i.invalid(key, "must be an integer")
	}
	return result
}

func (i *Inputs) Bool(key string) bool {
	value, ok := i.Lookup(key)
	if !ok {
		return false
	}
	result, err := strconv.ParseBool(value)
	if err != nil {
		i.invalid(key, "must be a boolean")
	}
	return result
}

func (i *Inputs) List(key string, fallback []string) []string {
	value, ok := i.Lookup(key)
	if !ok {
		return fallback
	}
	if value == "[]" {
		return []string{}
	}
	var list []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			list = append(list, item)
		}
	}
	return list
}

func (i *Inputs) invalid(key, reason string) {
	if i.err == nil {
		i.err = logging.Diagnostic(key + " " + reason)
	}
}

func (i *Inputs) Err() error { return i.err }

func (i *Inputs) Duration(key string) time.Duration {
	value, ok := i.Lookup(key)
	if !ok {
		return 0
	}
	duration, err := time.ParseDuration(value)
	if err != nil {
		i.invalid(key, "must be a duration")
	}
	return duration
}
