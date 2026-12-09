package app

import (
	"context"
	"errors"
	"expvar"
	"io"
	"net/http"

	"github.com/alkem-io/server-go/internal/domain"
)

// FileMetrics holds the legacy File expvar counters for one file process.
// Its observers are optional on app services that run outside that process.
type FileMetrics struct {
	storage, documents, replacements, repairs, ingests expvar.Map
}

// ReplicaMetrics is an operator's snapshot of the existing committed blob and replica ledger.
type ReplicaMetrics struct {
	Pending, UnderReplicated, NeverVerified, Terminal int64
	OldestPendingSeconds, LastSuccessAgeSeconds       float64
}

func (m *FileMetrics) Vars() map[string]expvar.Var {
	return map[string]expvar.Var{
		"storage_operations_total":       &m.storage,
		"document_operations_total":      &m.documents,
		"content_replace_outcomes_total": &m.replacements,
		"mime_repair_total":              &m.repairs,
		"ingest_outcomes_total":          &m.ingests,
	}
}

func (m *FileMetrics) StorageOp(operation string) {
	if m != nil {
		m.storage.Add(operation, 1)
	}
}

func (m *FileMetrics) DocumentOp(operation string) {
	if m != nil {
		m.documents.Add(operation, 1)
	}
}

func (m *FileMetrics) ObserveDownload(status int) {
	switch {
	case status == http.StatusNotModified:
		m.DocumentOp("download_not_modified")
	case status >= http.StatusOK && status < http.StatusMultipleChoices:
		m.DocumentOp("download")
	default:
		m.DocumentOp("download_failed")
	}
}

func (m *FileMetrics) ObserveIngest(err error) {
	if m != nil {
		m.ingests.Add(ingestOutcome(err), 1)
	}
}

func ingestOutcome(err error) string {
	var limit *http.MaxBytesError
	switch {
	case err == nil:
		return "accepted"
	case errors.Is(err, ErrFileSize), errors.As(err, &limit):
		return "rejected_over_limit"
	case errors.Is(err, ErrImagePixelBudget):
		return "rejected_pixel_budget"
	case errors.Is(err, ErrFileMIME), errors.Is(err, ErrFileQuota), errors.Is(err, domain.ErrInvalid):
		return "rejected_bucket_policy"
	case errors.Is(err, ErrUploadStalled):
		return "stalled"
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, context.Canceled):
		return "client_abort"
	default:
		return "failed_mid_stream"
	}
}

func (m *FileMetrics) observeReplace(err error, keptKnownMIME bool) {
	if m == nil {
		return
	}
	switch {
	case err == nil:
		m.DocumentOp("replace")
		if keptKnownMIME {
			m.replacements.Add("fallback_generic_sniff", 1)
		} else {
			m.replacements.Add("accepted", 1)
		}
	case errors.Is(err, ErrContentEmpty):
		m.replacements.Add("rejected_empty", 1)
	case errors.Is(err, ErrFileMIME):
		m.replacements.Add("rejected_mismatch", 1)
	default:
		m.ObserveIngest(err)
	}
}

func (m *FileMetrics) observeMIMERepair(totals [6]int) {
	if m != nil {
		m.repairs.Add("relabeled", int64(totals[repairApplied]))
		m.repairs.Add("unrecoverable", int64(totals[repairZeroBytes]))
		m.repairs.Add("skipped_not_office", int64(totals[repairNotOffice]))
		m.repairs.Add("errors", int64(totals[repairReadFailed]))
	}
}
