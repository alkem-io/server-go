package config

import (
	"os"
	"strings"
)

// Trust carries the trust gateway's settings for cmd/file. One invariant in both builds: presence reads no
// value, so a build without the signer never parses them; a build with the signer reads every value through Lookup (env over
// alkemio.yml, the gateway's own config.Load validating them) and refuses startup on any input Lookup could not read, which
// Err then reports (a non-scalar YAML value). Present is false when no TRUST_GATEWAY_* key is set: the deployment has no signer.
type Trust struct {
	Lookup    func(string) string
	Err       func() error
	SecretBox func() (SecretBox, error) // the keys that seal the SDK's handle, read only where a signer is mounted
	Present   bool
}

func loadTrust(inputs *Inputs) Trust {
	trust := Trust{Lookup: inputs.Get, Err: inputs.Err, SecretBox: LoadSecretBox}
	for _, key := range serviceSettings["file"] {
		if strings.HasPrefix(key, "trust_gateway_") {
			_, inEnv := os.LookupEnv(strings.ToUpper(key))
			_, inYAML := inputs.values[key]
			trust.Present = trust.Present || inEnv || inYAML
		}
	}
	return trust
}
