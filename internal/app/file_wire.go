package app

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

type FileAccessRequest struct {
	Owner *uuid.UUID `json:"owner,omitempty"`
	Slot  *string    `json:"slot,omitempty"`
}
type FileAccessResult struct {
	Allowed bool `json:"allowed"`
}

type DocumentSnapshotContent struct {
	FileID   uuid.UUID `json:"file_id"`
	WOPILock *string   `json:"wopi_lock"`
}

// InteractiveDocumentSnapshotRequest derives attribution only from the forwarded document-session token.
type InteractiveDocumentSnapshotRequest DocumentSnapshotContent

type ServiceDocumentSnapshotRequest struct {
	DocumentSnapshotContent
	Requester         uuid.UUID     `json:"requester"`
	Effective         uuid.UUID     `json:"effective"`
	Operation         FileOperation `json:"operation"`
	OperationResource uuid.UUID     `json:"operation_resource"`
	Assets            *[]uuid.UUID  `json:"assets,omitempty"`
}
type DocumentSnapshotResult struct {
	DocumentID     uuid.UUID `json:"document_id"`
	ContentFileID  uuid.UUID `json:"content_file_id"`
	ContentVersion int64     `json:"content_version"`
}
type DocumentRenameRequest struct {
	Name string `json:"name"`
}
type DocumentRenameResult struct {
	Name string `json:"name"`
}

type CollaborationFilePlacement struct {
	Document uuid.UUID   `json:"document"`
	Actor    uuid.UUID   `json:"actor"`
	Files    []uuid.UUID `json:"files"`
}

type FileCoreError struct {
	Code           string  `json:"code"`
	CurrentVersion *int64  `json:"current_version,omitempty"`
	CurrentLock    *string `json:"current_lock,omitempty"`
	Message        string  `json:"message,omitempty"`
}

func (r *FileAccessRequest) UnmarshalJSON(data []byte) error {
	type wire FileAccessRequest
	var value wire
	if _, err := DecodeStrictJSON(data, &value, "owner", "slot"); err != nil {
		return err
	}
	*r = FileAccessRequest(value)
	return nil
}
func (r *InteractiveDocumentSnapshotRequest) UnmarshalJSON(data []byte) error {
	type wire InteractiveDocumentSnapshotRequest
	var value wire
	fields, err := DecodeStrictJSON(data, &value, "file_id", "wopi_lock")
	if err != nil {
		return err
	}
	if err := requireSnapshotFields(fields, false); err != nil {
		return err
	}
	*r = InteractiveDocumentSnapshotRequest(value)
	return nil
}
func (r *ServiceDocumentSnapshotRequest) UnmarshalJSON(data []byte) error {
	type wire ServiceDocumentSnapshotRequest
	var value wire
	fields, err := DecodeStrictJSON(data, &value, "file_id", "assets", "wopi_lock", "requester", "effective", "operation", "operation_resource")
	if err != nil {
		return err
	}
	if err := requireSnapshotFields(fields, true); err != nil {
		return err
	}
	if value.Requester == uuid.Nil || value.Effective == uuid.Nil {
		return errors.New("snapshot identity must contain nonzero UUIDs")
	}
	if value.Operation != FileOperationUpdateContent || value.OperationResource == uuid.Nil {
		return errors.New("snapshot requires UPDATE_CONTENT and its resource")
	}
	if raw, present := fields["assets"]; present && string(raw) == "null" {
		return errors.New("assets cannot be null")
	}
	*r = ServiceDocumentSnapshotRequest(value)
	return nil
}
func (r *DocumentRenameRequest) UnmarshalJSON(data []byte) error {
	type wire DocumentRenameRequest
	var value wire
	fields, err := DecodeStrictJSON(data, &value, "name")
	if err != nil {
		return err
	}
	if raw, ok := fields["name"]; !ok || string(raw) == "null" {
		return errors.New("name is required")
	}
	*r = DocumentRenameRequest(value)
	return nil
}
func requireSnapshotFields(fields map[string]json.RawMessage, service bool) error {
	required := []string{"file_id", "wopi_lock"}
	if service {
		required = append(required, "requester", "effective", "operation", "operation_resource")
	}
	for _, name := range required {
		raw, ok := fields[name]
		if !ok || name != "wopi_lock" && string(raw) == "null" {
			return fmt.Errorf("%s is required", name)
		}
	}
	return nil
}
