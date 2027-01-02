package kind

import (
	"encoding/json"

	"github.com/alkem-io/server-go/internal/domain"
)

// Rewrites exactly one root post of the selected kind; other JSON values are preserved.
func rewriteBlueprintRoot(raw Blueprint, expectedKind string, rewrite func(map[string]json.RawMessage, map[string]json.RawMessage) error) (Blueprint, error) {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(raw, &envelope) != nil {
		return nil, domain.ErrInvalid
	}
	var root string
	var nodes []map[string]json.RawMessage
	if json.Unmarshal(envelope["root"], &root) != nil || root == "" || json.Unmarshal(envelope["nodes"], &nodes) != nil {
		return nil, domain.ErrInvalid
	}
	found := false
	for _, node := range nodes {
		var key string
		if json.Unmarshal(node["key"], &key) != nil {
			return nil, domain.ErrInvalid
		}
		if key != root {
			continue
		}
		if found {
			return nil, domain.ErrInvalid
		}
		found = true
		data, err := blueprintPostData(node, expectedKind)
		if err != nil {
			return nil, err
		}
		if err := rewrite(node, data); err != nil {
			return nil, err
		}
		node["data"], err = json.Marshal(data)
		if err != nil {
			return nil, err
		}
	}
	if !found {
		return nil, domain.ErrInvalid
	}
	var err error
	envelope["nodes"], err = json.Marshal(nodes)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope)
}

func blueprintPostData(node map[string]json.RawMessage, expectedKind string) (map[string]json.RawMessage, error) {
	var entityType, postKind string
	var data map[string]json.RawMessage
	if json.Unmarshal(node["type"], &entityType) != nil || entityType != "post" || json.Unmarshal(node["data"], &data) != nil || data == nil || json.Unmarshal(data["content_kind"], &postKind) != nil {
		return nil, domain.ErrInvalid
	}
	if postKind == "task_board" {
		if json.Unmarshal(data["board_framing"], &postKind) != nil {
			return nil, domain.ErrInvalid
		}
	}
	if postKind != expectedKind {
		return nil, domain.ErrInvalid
	}
	return data, nil
}
