package config

import (
	"crypto/ed25519"
	"time"

	"github.com/alkem-io/server-go/internal/logging"
)

// File configures the file container: download serving, the browser upload and the internal ingest listener.
type File struct {
	Logging           logging.Settings
	Unknown           *UnknownSettings // deployment keys the File service does not read: ignored, logged once at start
	Imaging           FileImaging
	CacheMaxResidence time.Duration
	Shared            Shared
	FileServe
	InternalAddress    string
	UploadPublicKeys   map[string]ed25519.PublicKey
	UploadStallTimeout time.Duration
	// ReplicaInterval paces the replication passes; it has no code default (legacy's 10 s floor is the deployments' value).
	ReplicaInterval time.Duration
	// WOPI configures the moved WOPI service; it is mounted only when its Collabora URL is set.
	WOPI    WOPI
	NATSURL string
	// Trust configures the imported trust gateway; with no TRUST_GATEWAY_* setting the deployment has no signer.
	Trust Trust
	// CollabInternalURL is collab's private h2c origin, the whiteboard PDF's source; unset, a whiteboard has no PDF.
	CollabInternalURL string
	PublicFileOrigin  string
}

func LoadFile() (File, error) {
	inputs, err := OpenInputs("file")
	if err != nil {
		return File{}, err
	}
	serve, err := loadFileServe(inputs)
	if err != nil {
		return File{}, err
	}
	keys, err := filePublicKeys("UPLOAD_PUBLIC_KEYS")
	if err != nil {
		return File{}, err
	}
	stall, err := positiveFileDuration(inputs, "FILE_UPLOAD_STALL_TIMEOUT", "30s")
	if err != nil {
		return File{}, logging.Diagnostic("FILE_UPLOAD_STALL_TIMEOUT must be a positive duration")
	}
	replicaInterval, err := time.ParseDuration(inputs.String("FILE_REPLICA_INTERVAL", ""))
	if err != nil || replicaInterval <= 0 {
		return File{}, logging.Diagnostic("FILE_REPLICA_INTERVAL is required: a positive duration such as 10s")
	}
	wopi, err := loadWOPI(inputs)
	if err != nil {
		return File{}, err
	}
	natsURL, err := fileBroker(inputs, wopi)
	if err != nil {
		return File{}, err
	}
	imaging, err := loadFileImaging(inputs)
	if err != nil {
		return File{}, err
	}
	collab, publicOrigin, err := loadFileCollaboration(inputs, wopi.BaseURL)
	if err != nil {
		return File{}, err
	}
	cache := struct {
		MaxResidence time.Duration `yaml:"max_residence"`
	}{MaxResidence: 7 * 24 * time.Hour}
	inputs.YAML("cache", &cache)
	if cache.MaxResidence <= 0 {
		return File{}, logging.Diagnostic("file.cache.max_residence must be a positive duration")
	}
	return File{Logging: inputs.Logging(), Unknown: inputs.UnknownSettings(), Imaging: imaging, CacheMaxResidence: cache.MaxResidence, Shared: inputs.Shared, FileServe: serve, InternalAddress: inputs.String("FILE_INTERNAL_ADDRESS", ":8443"), UploadPublicKeys: keys, UploadStallTimeout: stall,
		ReplicaInterval: replicaInterval, WOPI: wopi, NATSURL: natsURL, Trust: loadTrust(inputs), CollabInternalURL: collab, PublicFileOrigin: publicOrigin}, inputs.Err()
}

// fileBroker is the broker of the access changes that revoke Office tokens: with Office configured it has no default.
func fileBroker(inputs *Inputs, wopi WOPI) (string, error) {
	url := inputs.Get("NATS_URL")
	if wopi.CollaboraURL != "" && url == "" {
		return "", logging.Diagnostic("NATS_URL is required when WOPI_COLLABORA_URL is set")
	}
	return url, nil
}

func loadFileCollaboration(inputs *Inputs, fallback string) (internal, public string, err error) {
	internal, err = internalOrigin("COLLAB_INTERNAL_URL", inputs.Get("COLLAB_INTERNAL_URL"))
	if err != nil {
		return "", "", err
	}
	public = inputs.String("PUBLIC_BASE_URL", fallback)
	if internal != "" || public != "" {
		err = ValidatePublicOrigin(public)
	}
	return internal, public, err
}

func positiveFileDuration(inputs *Inputs, name, fallback string) (time.Duration, error) {
	value, err := time.ParseDuration(inputs.String(name, fallback))
	if err != nil || value <= 0 {
		return 0, logging.Diagnostic(name + " must be a positive duration")
	}
	return value, nil
}
