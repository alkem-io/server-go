package config

import (
	"os"

	"go.uber.org/zap/zapcore"

	"github.com/alkem-io/server-go/internal/logging"
)

func (i *Inputs) Logging() logging.Settings {
	settings := struct {
		Level         string `yaml:"level"`
		Format        string `yaml:"format"`
		AccessLog     bool   `yaml:"access_log"`
		RequestTiming bool   `yaml:"request_timing"`
	}{Level: "info", Format: "json"}
	i.YAML("logging", &settings)
	levelKey, formatKey := "logging.level", "logging.format"
	if value, ok := os.LookupEnv("LOG_LEVEL"); ok {
		settings.Level, levelKey = value, "LOG_LEVEL"
	}
	if value, ok := os.LookupEnv("LOG_FORMAT"); ok {
		settings.Format, formatKey = value, "LOG_FORMAT"
	}
	var level zapcore.Level
	switch settings.Level {
	case "debug", "info", "warn", "error":
		_ = level.UnmarshalText([]byte(settings.Level))
	default:
		if i.err == nil {
			i.err = logging.InvalidSetting(levelKey)
		}
	}
	if settings.Format != "json" && settings.Format != "console" && i.err == nil {
		i.err = logging.InvalidSetting(formatKey)
	}
	return logging.Settings{Level: level, Format: settings.Format, AccessLog: settings.AccessLog, RequestTiming: settings.RequestTiming}
}
