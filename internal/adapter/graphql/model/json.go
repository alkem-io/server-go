package model

import (
	"encoding/json"
	"io"

	"github.com/99designs/gqlgen/graphql"
)

type JSON = any

// MarshalJSON writes the value compact, as json.Marshal does, without the newline graphql.MarshalAny's Encoder appends,
// so a written response is already what json.Marshal of the envelope would write.
func MarshalJSON(value JSON) graphql.Marshaler {
	return graphql.WriterFunc(func(w io.Writer) {
		encoded, err := json.Marshal(jsonCollections(value))
		if err != nil {
			panic(err)
		}
		_, _ = w.Write(encoded)
	})
}

func UnmarshalJSON(value any) (JSON, error) {
	return jsonCollections(value), nil
}

func jsonCollections(value any) any {
	switch typed := value.(type) {
	case []any:
		result := make([]any, len(typed))
		for i, item := range typed {
			result[i] = jsonCollections(item)
		}
		return result
	case map[string]any:
		result := make(map[string]any, len(typed))
		for key, item := range typed {
			result[key] = jsonCollections(item)
		}
		return result
	default:
		return value
	}
}
