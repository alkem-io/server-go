package search

import (
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
)

// DocumentTextReader obtains searchable text from its owning private service, bounded by its source's field limit.
func DocumentTextReader(collab, file string, log *zap.Logger) func(context.Context, postgres.SearchEntity) string {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	// An extraction takes as long as the document needs; the consumer's context ends the call.
	client := &http.Client{Transport: &http.Transport{Protocols: protocols},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, row postgres.SearchEntity) string {
		var endpoint string
		limit := maxText
		switch row.DocType {
		case "richtext":
			endpoint = collab + "/internal/memos/" + row.ID.String() + "/markdown"
		case "excalidraw":
			endpoint = collab + "/internal/whiteboards/" + row.ID.String() + "/search-text"
		default:
			if len(row.ContentHash) == 32 && row.ContentSize > 0 {
				endpoint = file + "/internal/blob/" + hex.EncodeToString(row.ContentHash) + "/search-text?mime=" + url.QueryEscape(row.ContentMIME)
				limit = maxFileText
			}
		}
		if endpoint == "" {
			return ""
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return ""
		}
		response, err := client.Do(request)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("search document text source unreachable", zap.String("kind", row.DocType))
			}
			return ""
		}
		defer func() { _ = response.Body.Close() }()
		switch response.StatusCode {
		case http.StatusNotFound, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType:
			return ""
		case http.StatusOK:
			body, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
			if err == nil {
				return clip(string(body), limit)
			}
		}
		log.Warn("search document text source unreadable", zap.String("kind", row.DocType), zap.Int("status", response.StatusCode))
		return ""
	}
}
