package domain

import (
	"crypto/sha3"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/google/uuid"
)

type DocumentInitialization struct {
	DocumentID      uuid.UUID               `json:"document_id"`
	ExpectedVersion int64                   `json:"expected_version"`
	Fingerprint     string                  `json:"fingerprint"`
	Engine          string                  `json:"engine"`
	DocType         string                  `json:"doc_type"`
	Artifact        *InitializationArtifact `json:"artifact"`
	Assets          map[string]uuid.UUID    `json:"assets"`
}

type InitializationArtifact struct {
	FileID        uuid.UUID `json:"file_id"`
	Digest        string    `json:"digest"`
	Format        string    `json:"format"`
	FormatVersion int       `json:"format_version"`
}

func InitializationFromReceipt(kind string, receipt ReceiptDocument) (DocumentInitialization, error) {
	command := DocumentInitialization{
		DocumentID: receipt.ID, Engine: receipt.Engine, DocType: receipt.DocType,
		Assets: make(map[string]uuid.UUID, len(receipt.Assets)),
	}
	for digest, file := range receipt.Assets {
		command.Assets[digest] = file
	}
	if receipt.Artifact != nil {
		command.Artifact = &InitializationArtifact{
			FileID: command.Assets[receipt.Artifact.Asset], Digest: receipt.Artifact.Asset, Format: receipt.Artifact.Format,
			FormatVersion: receipt.Artifact.FormatVersion,
		}
	}
	fingerprint, err := command.SemanticFingerprint(kind)
	if err != nil {
		return DocumentInitialization{}, err
	}
	command.Fingerprint = fingerprint
	return command, nil
}

// SemanticFingerprint excludes physical file IDs and delivery IDs from the operation identity.
func (command DocumentInitialization) SemanticFingerprint(kind string) (string, error) {
	var digest, format, formatVersion any
	if command.Artifact != nil {
		digest, format, formatVersion = command.Artifact.Digest, command.Artifact.Format, command.Artifact.FormatVersion
	}
	digests := make([]string, 0, len(command.Assets))
	for key := range command.Assets {
		digests = append(digests, key)
	}
	sort.Strings(digests)
	raw, err := json.Marshal([]any{kind, command.Engine, command.DocType, command.ExpectedVersion, digest, format, formatVersion, digests})
	if err != nil {
		return "", err
	}
	hash := sha3.Sum256(raw)
	return fmt.Sprintf("%x", hash[:]), nil
}
