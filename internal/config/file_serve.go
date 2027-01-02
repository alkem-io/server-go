package config

import (
	"path/filepath"
	"strconv"
	"time"

	"github.com/alkem-io/server-go/internal/logging"
)

// FileServe configures the file container's download serving.
type FileServe struct {
	DB              DB
	Port            int
	CoreInternalURL string
	CoreTimeout     time.Duration
	CacheDirectory  string
	CacheBytes      int64
}

func loadFileServe(inputs *Inputs) (FileServe, error) {
	url := inputs.Get("DATABASE_URL")
	if url == "" {
		return FileServe{}, logging.Diagnostic("DATABASE_URL is required")
	}
	transactionTimeout, err := time.ParseDuration(inputs.Get("DB_TRANSACTION_TIMEOUT"))
	if err != nil || transactionTimeout < time.Millisecond {
		return FileServe{}, logging.Diagnostic("DB_TRANSACTION_TIMEOUT is required: a duration of at least 1ms such as 30s")
	}
	serve, err := loadFileServeFields(inputs)
	if err != nil {
		return FileServe{}, err
	}
	serve.DB = DB{URL: url, TransactionTimeout: transactionTimeout}
	return serve, nil
}

func loadFileServeFields(inputs *Inputs) (FileServe, error) {
	origin := inputs.String("CORE_INTERNAL_URL", "")
	if origin == "" {
		return FileServe{}, logging.Diagnostic("CORE_INTERNAL_URL is required")
	}
	cacheDirectory := inputs.String("FILE_CACHE_DIR", "")
	if !filepath.IsAbs(cacheDirectory) {
		return FileServe{}, logging.Diagnostic("FILE_CACHE_DIR must be an absolute path")
	}
	cacheBytes, err := strconv.ParseInt(inputs.String("FILE_CACHE_BYTES", ""), 10, 64)
	if err != nil || cacheBytes <= 0 {
		return FileServe{}, logging.Diagnostic("FILE_CACHE_BYTES must be positive")
	}
	timeout, err := positiveFileDuration(inputs, "FILE_CORE_TIMEOUT", "10s")
	if err != nil {
		return FileServe{}, logging.Diagnostic("FILE_CORE_TIMEOUT must be positive")
	}
	port, err := strconv.Atoi(inputs.String("FILE_PORT", "4003"))
	if err != nil || port < 0 || port > 65535 { // 0: the kernel picks a free port at the bind
		return FileServe{}, logging.Diagnostic("FILE_PORT must be a valid port")
	}
	return FileServe{Port: port, CoreInternalURL: origin, CoreTimeout: timeout, CacheDirectory: cacheDirectory, CacheBytes: cacheBytes}, nil
}
