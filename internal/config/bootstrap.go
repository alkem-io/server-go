package config

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/alkem-io/server-go/internal/logging"
)

type BootstrapStorageTarget struct {
	Name     string  `json:"name" yaml:"name"`
	Kind     string  `json:"kind" yaml:"kind"`
	Endpoint string  `json:"endpoint" yaml:"endpoint"`
	Bucket   *string `json:"bucket" yaml:"bucket"`
}

type BootstrapUser struct {
	Email         string   `json:"email" yaml:"email"`
	FirstName     string   `json:"first_name" yaml:"first_name"`
	LastName      string   `json:"last_name" yaml:"last_name"`
	DisplayName   string   `json:"display_name" yaml:"display_name"`
	PlatformRoles []string `json:"platform_roles" yaml:"platform_roles"`
}

func loadBootstrap(cfg *Bootstrap, production bool, inputs *Inputs) error {
	var yaml struct {
		StorageTargets []BootstrapStorageTarget `yaml:"storage_targets"`
		ExtraUsers     []BootstrapUser          `yaml:"extra_users"`
	}
	inputs.YAML("bootstrap", &yaml)
	cfg.StorageTargets, cfg.ExtraUsers = yaml.StorageTargets, yaml.ExtraUsers
	if err := readBootstrapList(inputs, "FILE_STORAGE_CONFIG", &cfg.StorageTargets); err != nil {
		return err
	}
	if err := readBootstrapList(inputs, "BOOTSTRAP_EXTRA_USERS_CONFIG", &cfg.ExtraUsers); err != nil {
		return err
	}
	if production && len(cfg.ExtraUsers) > 0 {
		return logging.Diagnostic("BOOTSTRAP_EXTRA_USERS_CONFIG lists development users in production")
	}
	return nil
}

func readBootstrapList[T any](inputs *Inputs, key string, result *[]T) error {
	path := inputs.Get(key)
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // deployment-supplied configuration path
	if err != nil {
		return logging.Diagnostic("read " + key).Annotate(fmt.Errorf("%s: %w", key, err))
	}
	if err := json.Unmarshal(data, result); err != nil {
		return logging.Diagnostic("decode " + key).Annotate(fmt.Errorf("%s: %w", key, err))
	}
	if *result == nil {
		return logging.Diagnostic(key + " must contain a JSON array")
	}
	return nil
}
