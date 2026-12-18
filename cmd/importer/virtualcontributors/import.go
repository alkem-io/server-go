package virtualcontributors

import (
	"context"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/cmd/importer/spaces"
	"github.com/alkem-io/server-go/internal/secretbox"
)

//go:embed source.sql
var sourceSQL string

//go:embed personas.sql
var personasSQL string

//go:embed stage.sql
var stageSQL string

//go:embed write.sql
var writeSQL string

type persona struct {
	ID          uuid.UUID        `json:"id"`
	ServerID    *uuid.UUID       `json:"server_id"`
	CreatedAt   time.Time        `json:"created_at"`
	UpdatedAt   time.Time        `json:"updated_at"`
	Engine      string           `json:"engine"`
	Prompts     json.RawMessage  `json:"prompts,omitempty"`
	PromptGraph *json.RawMessage `json:"prompt_graph,omitempty"`
	IngestedAt  *time.Time       `json:"ingested_at"`
	External    *struct {
		APIKey      string  `json:"apiKey"`
		AssistantID string  `json:"assistantId"`
		Model       *string `json:"model"`
	} `json:"external,omitempty"`
	Config     map[string]any `json:"config"`
	SecretID   *uuid.UUID     `json:"secret_id"`
	Ciphertext string         `json:"ciphertext"`
	Refusal    string         `json:"refusal,omitempty"`
}

var errLegacyKeyRequired = errors.New("import: --legacy-encryption-key-file is required for encrypted persona configuration")

func (key LegacyKey) Preflight(ctx context.Context, source pgx.Tx) error {
	if len(key) == 32 {
		return nil
	}
	var encrypted bool
	if err := source.QueryRow(ctx, personasSQL+`
SELECT EXISTS(SELECT FROM personas WHERE refusal IS NULL
 AND (nullif(external->>'assistantId','') IS NOT NULL OR nullif(external->>'apiKey','') IS NOT NULL))`).Scan(&encrypted); err != nil {
		return err
	}
	if encrypted {
		return errLegacyKeyRequired
	}
	return nil
}

func (key LegacyKey) Import(ctx context.Context, source, target pgx.Tx, report receipt.Report) error {
	var projection struct {
		Contributors   json.RawMessage `json:"contributors"`
		Assistants     json.RawMessage `json:"assistants"`
		Servers        json.RawMessage `json:"servers"`
		KnowledgeBases json.RawMessage `json:"knowledge_bases"`
		Personas       []persona       `json:"personas"`
	}
	if err := source.QueryRow(ctx, personasSQL+sourceSQL).Scan(&projection); err != nil {
		return err
	}
	for i := range projection.Personas {
		p := &projection.Personas[i]
		if p.Refusal != "" {
			p.External = nil
			continue
		}
		if err := p.prepare(key); err != nil {
			return err
		}
	}
	data, err := json.Marshal(projection)
	if err != nil {
		return err
	}
	if _, err := target.Exec(ctx, stageSQL, pgx.QueryExecModeSimpleProtocol, string(data)); err != nil {
		return err
	}
	if err := spaces.Mint(ctx, target, report, "import_b_vc", `SELECT id,id,parent_id,'virtual_contributor','virtual_contributor',handle
 FROM import_b_vc WHERE refusal IS NULL`); err != nil {
		return err
	}
	if _, err := target.Exec(ctx, writeSQL); err != nil {
		return err
	}
	return report.ReadOutcomes(ctx, target, `
SELECT 'VCA01',id,refusal IS NULL,refusal FROM import_b_vc
UNION ALL SELECT 'VCA01/assistant',id,true,NULL FROM import_b_assistant
UNION ALL SELECT 'VCA01/assistant_capabilities',id,refusal IS NULL AND value_id IS NOT NULL,refusal FROM import_b_assistant_capability
UNION ALL SELECT 'VCA01/promote',id,refusal IS NULL,refusal FROM import_b_vc WHERE promote
UNION ALL SELECT 'VCA02',id,refusal IS NULL,refusal FROM import_b_persona
UNION ALL SELECT 'TPL02',id,refusal IS NULL,refusal FROM import_b_kb
UNION ALL SELECT 'SPC05/knowledge_base',id,refusal IS NULL,refusal FROM import_b_kb`)
}

func (p *persona) prepare(key LegacyKey) error {
	p.Config = map[string]any{"prompts": p.Prompts}
	if p.PromptGraph != nil {
		p.Config["prompt_graph"] = p.PromptGraph
	}
	in := p.External
	p.External = nil
	if in == nil {
		return nil
	}
	external := map[string]any{}
	if in.Model != nil {
		p.Config["model"] = *in.Model
	}
	if in.AssistantID != "" {
		assistant, err := openLegacy(key, in.AssistantID)
		if err != nil {
			p.Refusal = "invalid_persona_assistant_envelope"
			return nil
		}
		external["assistant_id"] = string(assistant)
		clear(assistant)
	}
	if in.APIKey != "" {
		plain, err := openLegacy(key, in.APIKey)
		if err != nil {
			p.Refusal = "invalid_persona_key_envelope"
			return nil
		}
		defer clear(plain)
		sealingKey, err := secretbox.NewKey(1, key)
		if err != nil {
			return err
		}
		id, err := uuid.NewV7()
		if err != nil {
			return err
		}
		p.SecretID = &id
		p.Ciphertext = hex.EncodeToString(secretbox.Seal(sealingKey, id, plain))
		external["secret_id"] = id
	}
	if len(external) != 0 {
		p.Config["external"] = external
	}
	return nil
}
