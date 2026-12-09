package app_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestInteractiveSnapshotRejectsEveryBodyActorIncludingNull(t *testing.T) {
	id := uuid.New()
	valid := `{"file_id":"` + id.String() + `","wopi_lock":null}`
	var interactive app.InteractiveDocumentSnapshotRequest
	require.NoError(t, json.Unmarshal([]byte(valid), &interactive))
	require.Equal(t, id, interactive.FileID)
	require.Nil(t, interactive.WOPILock)
	for _, key := range []string{"actor_id", "actor", "created_by", "requester", "effective"} {
		for _, actor := range []string{`null`, `"` + id.String() + `"`} {
			body := valid[:len(valid)-1] + `,"` + key + `":` + actor + `}`
			require.Error(t, json.Unmarshal([]byte(body), &interactive), "interactive body cannot provide attribution")
		}
	}
	var service app.ServiceDocumentSnapshotRequest
	body := valid[:len(valid)-1] + `,"requester":"` + id.String() + `","effective":"` + id.String() + `","operation":"UPDATE_CONTENT","operation_resource":"` + id.String() + `"}`
	require.NoError(t, json.Unmarshal([]byte(body), &service))
	require.Equal(t, id, service.Requester)
	require.Equal(t, id, service.Effective)
	require.Equal(t, id, service.FileID)
	var fields map[string]any
	require.NoError(t, json.Unmarshal([]byte(valid), &fields))
	for _, missing := range []string{"file_id", "wopi_lock"} {
		copyFields := map[string]any{}
		for key, value := range fields {
			if key != missing {
				copyFields[key] = value
			}
		}
		raw, err := json.Marshal(copyFields)
		require.NoError(t, err)
		require.Error(t, json.Unmarshal(raw, &interactive), missing)
	}
	require.Error(t, json.Unmarshal([]byte(valid), &service), "service attribution is mandatory")
	raw, err := json.Marshal(interactive)
	require.NoError(t, err)
	require.JSONEq(t, valid, string(raw), "interactive serialization cannot acquire identity fields")
}

func TestFileCoreRequestsAreStrictAndKeepOptionalOccurrenceContext(t *testing.T) {
	id := uuid.New()
	role := "avatar"
	request := app.FileAccessRequest{Owner: &id, Slot: &role}
	raw, err := json.Marshal(request)
	require.NoError(t, err)
	require.JSONEq(t, `{"owner":"`+id.String()+`","slot":"avatar"}`, string(raw))
	var decoded app.FileAccessRequest
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, request, decoded)
	require.NoError(t, json.Unmarshal([]byte(`{}`), &decoded))
	require.Nil(t, decoded.Owner)
	require.Nil(t, decoded.Slot)
	for _, body := range []string{`null`, `[]`, `42`, `{"actor_id":null}`, `{"grace":10}`, `{"owner":"bad"}`, `{"slot":false}`, `{} {}`} {
		require.Error(t, json.Unmarshal([]byte(body), &decoded), body)
	}
	var rename app.DocumentRenameRequest
	require.NoError(t, json.Unmarshal([]byte(`{"name":"  dotted.name  "}`), &rename))
	require.Equal(t, "  dotted.name  ", rename.Name, "normalization belongs to the core rename intent")
	for _, body := range []string{`{}`, `null`, `{"name":null}`, `{"name":1}`, `{"name":"valid","actor_id":null}`, `{"name":"valid","extra":true}`} {
		require.Error(t, json.Unmarshal([]byte(body), &rename), body)
	}
}

func TestFileCoreResultsPreserveCanonicalNamesAndZeroConflictVersion(t *testing.T) {
	id := uuid.New()
	version := int64(0)
	lock := "current"
	result := app.DocumentSnapshotResult{DocumentID: id, ContentFileID: id, ContentVersion: version}
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	require.JSONEq(t, `{"document_id":"`+id.String()+`","content_file_id":"`+id.String()+`","content_version":0}`, string(raw))
	conflict := app.FileCoreError{Code: "VERSION_CONFLICT", CurrentVersion: &version, CurrentLock: &lock}
	raw, err = json.Marshal(conflict)
	require.NoError(t, err)
	require.JSONEq(t, `{"code":"VERSION_CONFLICT","current_version":0,"current_lock":"current"}`, string(raw))
	var decoded app.FileCoreError
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, conflict, decoded)
	raw, err = json.Marshal(app.DocumentRenameResult{Name: "name"})
	require.NoError(t, err)
	require.JSONEq(t, `{"name":"name"}`, string(raw))
	var denied app.FileAccessResult
	require.NoError(t, json.Unmarshal([]byte(`{}`), &denied))
	require.False(t, denied.Allowed)
}

func TestFileCoreRejectsCaseAliasesAndKnownFieldOverrides(t *testing.T) {
	id := uuid.NewString()
	other := uuid.NewString()
	for _, body := range []string{`{"OWNER":"` + id + `"}`, `{"owner":"` + id + `","OWNER":"` + other + `"}`, `{"ROLE":"avatar"}`} {
		var access app.FileAccessRequest
		require.Error(t, json.Unmarshal([]byte(body), &access), body)
	}
	for _, body := range []string{`{"NAME":"aliased"}`, `{"name":"declared","NAME":"overridden"}`} {
		var rename app.DocumentRenameRequest
		require.Error(t, json.Unmarshal([]byte(body), &rename), body)
	}
	for _, body := range []string{
		`{"file_id":"` + id + `","FILE_ID":"` + other + `","wopi_lock":null}`,
		`{"file_id":"` + id + `","assets":[],"ASSETS":[],"wopi_lock":null}`,
		`{"file_id":"` + id + `","assets":[],"wopi_lock":null,"TEXT_SNAPSHOT":"unknown"}`,
	} {
		var interactive app.InteractiveDocumentSnapshotRequest
		require.Error(t, json.Unmarshal([]byte(body), &interactive), body)
		var service app.ServiceDocumentSnapshotRequest
		serviceBody := body[:len(body)-1] + `,"requester":"` + id + `","effective":"` + id + `","operation":"UPDATE_CONTENT","operation_resource":"` + id + `"}`
		require.Error(t, json.Unmarshal([]byte(serviceBody), &service), serviceBody)
	}
}

func TestSnapshotAssetsPresenceDistinguishesPreserveFromClear(t *testing.T) {
	id := uuid.NewString()
	base := `{"file_id":"` + id + `","wopi_lock":null,"requester":"` + id + `","effective":"` + id + `","operation":"UPDATE_CONTENT","operation_resource":"` + id + `"}`
	var service app.ServiceDocumentSnapshotRequest
	require.NoError(t, json.Unmarshal([]byte(base), &service))
	require.Nil(t, service.Assets)
	raw, err := json.Marshal(service)
	require.NoError(t, err)
	require.JSONEq(t, base, string(raw))
	for _, patch := range []string{`,"assets":[]`, `,"assets":["` + id + `"]`} {
		body := base[:len(base)-1] + patch + `}`
		require.NoError(t, json.Unmarshal([]byte(body), &service))
		require.NotNil(t, service.Assets)
		raw, err = json.Marshal(service)
		require.NoError(t, err)
		require.JSONEq(t, body, string(raw))
	}
	for _, patch := range []string{`,"assets":null`, `,"text_snapshot":"retired"`} {
		require.Error(t, json.Unmarshal([]byte(base[:len(base)-1]+patch+`}`), &service))
	}
	interactive := `{"file_id":"` + id + `","wopi_lock":null}`
	for _, patch := range []string{`,"assets":[]`, `,"assets":null`, `,"text_snapshot":"stale"`, `,"text_snapshot":null`} {
		var request app.InteractiveDocumentSnapshotRequest
		require.Error(t, json.Unmarshal([]byte(interactive[:len(interactive)-1]+patch+`}`), &request))
	}
}

func TestServiceSnapshotRequiresTheExplicitIdentityPair(t *testing.T) {
	id := uuid.New()
	base := map[string]any{"file_id": id, "wopi_lock": nil, "requester": id, "effective": uuid.New(), "operation": app.FileOperationUpdateContent, "operation_resource": id}
	for _, key := range []string{"requester", "effective"} {
		for _, invalid := range []any{nil, uuid.Nil, "not-a-uuid", 17} {
			body := make(map[string]any, len(base))
			for name, value := range base {
				body[name] = value
			}
			body[key] = invalid
			raw, err := json.Marshal(body)
			require.NoError(t, err)
			var request app.ServiceDocumentSnapshotRequest
			require.Error(t, json.Unmarshal(raw, &request), "%s=%v", key, invalid)
		}
		body := make(map[string]any, len(base))
		for name, value := range base {
			if name != key {
				body[name] = value
			}
		}
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		var request app.ServiceDocumentSnapshotRequest
		require.Error(t, json.Unmarshal(raw, &request), "missing %s", key)
	}
}
