package http

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/whiteboard"
)

var whiteboardImportSchema = `{"type":"object","additionalProperties":false,"required":["whiteboardId","scene"],"properties":{"whiteboardId":{"type":"string","format":"uuid"},"scene":{"type":"object","additionalProperties":false,"required":["type","version","elements"],"properties":{"type":{"const":"excalidraw"},"version":{"const":2},"elements":{"type":"array","minItems":1,"items":{"type":"object","required":["type"]}},"source":{"type":"string"},"appState":{"type":"object"},"files":{"type":"object","additionalProperties":{"type":"object","additionalProperties":false,"required":["id","mimeType"],"properties":{"id":{"type":"string","minLength":1},"mimeType":{"enum":["` + strings.Join(app.WhiteboardImportImageMIMEs, `","`) + `"]},"dataURL":{"type":"string"},"created":{"type":"number"},"lastRetrieved":{"type":"number"}}}}}},"sourceFiles":{"type":"object","additionalProperties":{"type":"object","additionalProperties":false,"required":["fileID"],"properties":{"fileID":{"type":"string","format":"uuid"}}}}}}`

func callImportWhiteboard(w http.ResponseWriter, ctx context.Context, edit app.WhiteboardEditService, _ app.MCPResourceService, arguments json.RawMessage) *mcpResult {
	var args struct {
		WhiteboardID uuid.UUID                  `json:"whiteboardId"`
		Scene        json.RawMessage            `json:"scene"`
		SourceFiles  map[string]json.RawMessage `json:"sourceFiles"`
	}
	keys, err := app.DecodeStrictJSON(arguments, &args, "whiteboardId", "scene", "sourceFiles")
	if err != nil || (keys["sourceFiles"] != nil && args.SourceFiles == nil) {
		return mcpWhiteboardResult(w, ctx, app.WhiteboardEditResult{}, domain.ErrInvalid, uuid.Nil, 0)
	}
	var scene struct {
		Type     string                     `json:"type"`
		Version  float64                    `json:"version"`
		Elements []json.RawMessage          `json:"elements"`
		Source   *string                    `json:"source"`
		AppState map[string]any             `json:"appState"`
		Files    map[string]json.RawMessage `json:"files"`
	}
	keys, err = app.DecodeStrictJSON(args.Scene, &scene, "type", "version", "elements", "source", "appState", "files")
	if err != nil || scene.Type != "excalidraw" || scene.Version != 2 || (keys["source"] != nil && scene.Source == nil) ||
		(keys["appState"] != nil && scene.AppState == nil) || (keys["files"] != nil && scene.Files == nil) {
		return mcpWhiteboardResult(w, ctx, app.WhiteboardEditResult{}, domain.ErrInvalid, args.WhiteboardID, 0)
	}
	_, imageKeys, valid := whiteboard.DecodeImportElements(scene.Elements)
	if !valid {
		return mcpWhiteboardResult(w, ctx, app.WhiteboardEditResult{}, domain.ErrInvalid, args.WhiteboardID, 0)
	}
	assets, err := mcpWhiteboardImportSources(imageKeys, scene.Files, args.SourceFiles)
	if err != nil {
		return mcpWhiteboardResult(w, ctx, app.WhiteboardEditResult{}, err, args.WhiteboardID, 0)
	}
	result, err := edit.Import(ctx, args.WhiteboardID, scene.Elements, assets)
	return mcpWhiteboardResult(w, ctx, result, err, args.WhiteboardID, 0)
}

func mcpWhiteboardImportSources(keys map[string]struct{}, files, sources map[string]json.RawMessage) (map[string]app.WhiteboardImportAsset, error) {
	assets := make(map[string]app.WhiteboardImportAsset, len(keys))
	for key := range keys {
		assets[key] = app.WhiteboardImportAsset{}
	}
	for key, raw := range sources {
		var source struct {
			FileID uuid.UUID `json:"fileID"`
		}
		_, referenced := assets[key]
		if _, err := app.DecodeStrictJSON(raw, &source, "fileID"); err != nil || source.FileID == uuid.Nil || !referenced {
			return nil, domain.ErrInvalid
		}
		assets[key] = app.WhiteboardImportAsset{Source: source.FileID}
	}
	for key, raw := range files {
		asset, referenced := assets[key]
		embedded, err := mcpWhiteboardImportFile(key, raw, referenced, asset.Source != uuid.Nil)
		if err != nil {
			return nil, err
		}
		if len(embedded.Data) != 0 {
			assets[key] = embedded
		}
	}
	for _, asset := range assets {
		if asset.Source == uuid.Nil && len(asset.Data) == 0 {
			return nil, domain.ErrInvalid
		}
	}
	return assets, nil
}

func mcpWhiteboardImportFile(key string, raw json.RawMessage, referenced, mapped bool) (app.WhiteboardImportAsset, error) {
	var file struct {
		ID            string  `json:"id"`
		MIME          string  `json:"mimeType"`
		DataURL       *string `json:"dataURL"`
		Created       float64 `json:"created"`
		LastRetrieved float64 `json:"lastRetrieved"`
	}
	keys, err := app.DecodeStrictJSON(raw, &file, "id", "mimeType", "dataURL", "created", "lastRetrieved")
	if err != nil || key == "" || file.ID != key || !slices.Contains(app.WhiteboardImportImageMIMEs, file.MIME) {
		return app.WhiteboardImportAsset{}, domain.ErrInvalid
	}
	for _, value := range keys {
		if string(value) == "null" {
			return app.WhiteboardImportAsset{}, domain.ErrInvalid
		}
	}
	if !referenced || file.DataURL == nil {
		return app.WhiteboardImportAsset{}, nil
	}
	encoded, found := strings.CutPrefix(*file.DataURL, "data:"+file.MIME+";base64,")
	content, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if mapped || !found || err != nil || len(content) == 0 || base64.StdEncoding.EncodeToString(content) != encoded {
		return app.WhiteboardImportAsset{}, domain.ErrInvalid
	}
	return app.WhiteboardImportAsset{MIME: file.MIME, Data: content}, nil
}
