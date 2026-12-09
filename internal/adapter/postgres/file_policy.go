package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"

	"github.com/alkem-io/server-go/internal/app"
)

func loadFilePolicy(ctx context.Context, q pgscope.Unbound, data *RegistryData) error {
	seconds, err := q.LoadRegistryFileStagingGrace(ctx)
	if err != nil {
		return fmt.Errorf("registry: file staging grace: %w", err)
	}
	data.FileStagingGrace = time.Duration(*seconds) * time.Second
	policy, err := q.LoadFileProcessingPolicy(ctx)
	if err != nil {
		return fmt.Errorf("registry: file policy: %w", err)
	}
	var processing app.FileProcessing
	if err = json.Unmarshal(policy, &processing); err != nil {
		return fmt.Errorf("registry: file processing: %w", err)
	}
	data.FileProcessing = processing
	return nil
}
