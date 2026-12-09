package app_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestStrictJSONRejectsUndeclaredDuplicateAndTrailingKeys(t *testing.T) {
	var value struct {
		Name     string  `json:"name"`
		Count    int     `json:"count"`
		Nullable *string `json:"nullable"`
	}
	fields, err := app.DecodeStrictJSON([]byte(`{"name":"kept","count":2,"nullable":null}`), &value, "name", "count", "nullable")
	require.NoError(t, err)
	require.Equal(t, "kept", value.Name)
	require.Equal(t, 2, value.Count)
	require.Nil(t, value.Nullable)
	require.JSONEq(t, `null`, string(fields["nullable"]))
	for _, malformed := range []string{
		``, `null`, `[]`, `42`, `{"name":`, `{"name":"ok"`, `{"name":"ok",}`,
		`{"name":42}`, `{"unknown":true}`, `{"NAME":"wrong case"}`,
		`{"name":"first","NAME":"override"}`, `{"name":"first","name":"duplicate"}`,
		`{"name":"first","\u006eame":"escaped duplicate"}`, `{} {}`, `{} garbage`,
	} {
		_, err := app.DecodeStrictJSON([]byte(malformed), &value, "name", "count", "nullable")
		require.Error(t, err, malformed)
	}
	fields, err = app.DecodeStrictJSON([]byte(`{}`), &value, "name", "count", "nullable")
	require.NoError(t, err, "required-field policy belongs to the caller")
	require.Empty(t, fields)
	var raw map[string]json.RawMessage
	_, err = app.DecodeStrictJSON([]byte(`{"name":"value"}`), &raw, "name")
	require.NoError(t, err)
	require.JSONEq(t, `"value"`, string(raw["name"]))
}
