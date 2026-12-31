package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/appsome/ix/runtime/events"
)

// Providers answer the calls that only the service can: what a tenant owns and uses,
// the jobs on its data, the replay of its events and the transfer of a resource. Each
// is optional: without it, its calls answer 501.
//
// An error of a provider is answered with 500, and its text goes to the log alone. To
// tell the caller why a request is refused, return a *Refusal.
type Providers struct {
	Inventory Inventory
	Usage     Usage
	DataJobs  DataJobs
	Events    EventLog
	Transfers Transfers
}

// Refusal is an error of a provider that the caller is told.
type Refusal struct {
	// Status is the status of the answer. It must be one that the operation has in
	// the OpenAPI document, or 501; with another one the answer is 500.
	Status int
	// Code is the value of "error", such as "archive_required".
	Code string
	// Field names what the refusal is about in the request, if anything.
	Field string
	// Message says why, to a person. No secret, and no data of a tenant.
	Message string
}

func (r *Refusal) Error() string {
	if r.Message == "" {
		return r.Code
	}
	return r.Code + ": " + r.Message
}

// Refusals that the OpenAPI document names.
var (
	// ErrNotOffered is for a provider that does only a part of its calls: 501.
	ErrNotOffered = &Refusal{Status: http.StatusNotImplemented, Code: codeNotImplemented}
	// ErrInvalidCursor is for a cursor that no page of the inventory gave.
	ErrInvalidCursor = &Refusal{Status: http.StatusBadRequest, Code: codeInvalidField, Field: "cursor", Message: "is not the next_cursor of a page"}
	// ErrExpiredDate is for the usage of a day that the service no longer keeps.
	ErrExpiredDate = &Refusal{Status: http.StatusGone, Code: "expired_date", Field: "date", Message: "is before the days that the service keeps"}
	ErrJobNotFound = &Refusal{Status: http.StatusNotFound, Code: "job_not_found"}
	// ErrResourceNotFound is for a transfer of a resource that the org does not have.
	ErrResourceNotFound = &Refusal{Status: http.StatusNotFound, Code: codeResourceNotFound}
	// ErrUnsupportedType is for a transfer of a resource of a type that stays where
	// it is.
	ErrUnsupportedType = &Refusal{Status: http.StatusUnprocessableEntity, Code: codeUnsupportedType, Field: "urn", Message: "resources of this type cannot be transferred"}
)

// Inventory lists what a tenant owns, so that the platform can compare it with the
// usage.
type Inventory interface {
	// Inventory returns a page of the resources of the type whose own org is orgID,
	// ordered by id, and how many there are in all. The type is one of the resources
	// of the manifest. A cursor that it did not give is ErrInvalidCursor.
	Inventory(ctx context.Context, orgID string, q InventoryQuery) (InventoryPage, error)
}

// InventoryQuery is what a page of the inventory is asked to be.
type InventoryQuery struct {
	Type            string
	IncludeInactive bool   // what inactive means is up to the type
	Limit           int    // 1 to 5000
	Cursor          string // NextCursor of the page before; "" for the first page
}

// InventoryPage is a page of the inventory.
type InventoryPage struct {
	// Count is how many resources there are, and not the size of the page.
	Count int64
	Items []InventoryItem
	// NextCursor is "" after the last page.
	NextCursor string
	// AsOf is when the inventory was read; the time of the request when zero.
	AsOf time.Time
}

// InventoryItem is one resource. The control plane adds its URN.
type InventoryItem struct {
	ID    string
	Attrs map[string]string // a few attributes; which ones is up to the type
}

// Usage answers with the facts that billing counts.
type Usage interface {
	// Usage returns what the org itself used of the meter on the UTC day that starts
	// at day: one row for each subject. The meter is one of the manifest, and the day
	// is today or before it. A day that is no longer kept is ErrExpiredDate.
	Usage(ctx context.Context, orgID, meter string, day time.Time) (UsageReport, error)
}

// UsageReport is the usage of one org, one meter and one day.
type UsageReport struct {
	// Complete says that the rows of the day do not change any more. The control
	// plane answers false for today whatever this says.
	Complete bool
	// AsOf is the time just before the facts were read; that of the request when zero.
	AsOf time.Time
	// Rows are sorted by the control plane.
	Rows []UsageRow
}

// UsageRow is what one subject used.
type UsageRow struct {
	// SubjectKey is what was used: the id of a resource of the inventory, where the
	// meter counts resources.
	SubjectKey string
	Quantity   int64          // in the unit of the meter
	Attrs      map[string]any // what describes the subject
}

// DataJobs runs the jobs on the data of a tenant: its export, its archive and its
// purge. A method only queues the work, and answers with the job; a worker of the
// service does it later. A method that the service does not offer returns
// ErrNotOffered.
type DataJobs interface {
	// Export queues an export of the data of the org itself. While one is queued or
	// running, it returns that job.
	Export(ctx context.Context, orgID string, req ExportRequest) (DataJob, error)
	// Archive queues the archive of a cancelled tenant. While one that was asked for
	// the same is queued or running, it returns that job.
	Archive(ctx context.Context, orgID string, req ArchiveRequest) (DataJob, error)
	// Purge returns the job that deletes the data of the org: the one that is queued
	// or running when there is one, the one that succeeded when the data is deleted
	// already, and a new one otherwise. The tenant is cancelled, and tx holds its
	// row locked while Purge runs. Queue the job in tx: the job is then stored when
	// the tenant is marked as being purged and not otherwise, and the purge needs one
	// connection to the database. Do not commit tx or roll it back. What Purge does
	// outside tx is not undone when the purge fails, and must not write to the row
	// of the tenant: it would wait for tx. When Purge returns a job, the tenant is
	// being purged; the worker that deletes the data tells the store of the tenants
	// when it is done (Store.Purged of the tenancy block). Nothing but this method
	// deletes the data of a tenant.
	Purge(ctx context.Context, tx *sql.Tx, orgID, requestedBy string) (DataJob, error)
	// Job returns the job of the org, or ErrJobNotFound.
	Job(ctx context.Context, orgID, jobID string) (DataJob, error)
}

// ExportRequest is what an export is asked to be.
type ExportRequest struct {
	// Unmasked asks for the values that an export masks as they are. Refuse it with
	// a Refusal of 403 and the field "unmasked" unless the caller may.
	Unmasked    bool
	RequestedBy string // the subject of the token
}

// ArchiveRequest is what an archive is asked to be.
type ArchiveRequest struct {
	// RetainUntil is the moment until which the archive is kept: the end of the day
	// that was asked for, in UTC. Zero is the default of the service.
	RetainUntil time.Time
	Reason      string // 500 characters at most
	RequestedBy string // the subject of the token
}

// The kinds and the statuses of a DataJob.
const (
	JobExport  = "export"
	JobArchive = "archive"
	JobPurge   = "purge"

	JobQueued    = "queued"
	JobRunning   = "running"
	JobSucceeded = "succeeded"
	JobFailed    = "failed"
)

// DataJob is a job on the data of a tenant, as the platform reads it.
type DataJob struct {
	ID          string    `json:"id"` // a UUID
	OrgID       string    `json:"org_id"`
	Kind        string    `json:"kind"`
	Status      string    `json:"status"`
	RequestedBy string    `json:"requested_by"`
	CreatedAt   time.Time `json:"created_at"`
	StartedAt   time.Time `json:"started_at,omitzero"`
	CompletedAt time.Time `json:"completed_at,omitzero"`
	// Masked is for an export: whether the values that the service masks are masked.
	Masked *bool `json:"masked,omitempty"`
	// Counts are the rows per dataset of a job that succeeded; of a purge, the rows
	// that it deleted.
	Counts    map[string]int64 `json:"counts,omitempty"`
	SHA256    string           `json:"sha256,omitempty"`
	SizeBytes int64            `json:"size_bytes,omitempty"`
	// RetainUntil, Reason and ManifestKey are for an archive.
	RetainUntil time.Time `json:"retain_until,omitzero"`
	Reason      string    `json:"reason,omitempty"`
	ManifestKey string    `json:"manifest_key,omitempty"`
	// DownloadURL is for an export that succeeded: a URL that works without a token,
	// and so a secret.
	DownloadURL       string    `json:"download_url,omitempty"`
	DownloadExpiresAt time.Time `json:"download_expires_at,omitzero"`
	// Error says why the job failed, in words without a secret or data of the tenant.
	Error string `json:"error,omitempty"`
}

// EventLog replays the events that the service published. The Store of the outbox
// block fits.
type EventLog interface {
	// ListPublished returns the events of the replay in the order of their numbers,
	// and the number to ask After next. That is the number of the last event of the
	// page, or a higher one when the page is not full and no event of the replay has
	// a number up to it: a caller that waits for events that are rare then does not
	// make the log read the same rows at every call. 0 leaves it to the page.
	ListPublished(ctx context.Context, replay events.Replay) (page []events.Published, next int64, err error)
}

// Transfers moves a resource to another org.
type Transfers interface {
	// Transfer moves the resource and what belongs to it, in one transaction. The org
	// that has it and the org that gets it are tenants, the second an active one. No
	// such resource in the org is ErrResourceNotFound, a type that cannot be moved
	// ErrUnsupportedType. A *tenancy.LimitExceededError and
	// tenancy.ErrTenantSuspended are answered with 409.
	Transfer(ctx context.Context, t Transfer) (TransferResult, error)
}

// Transfer is the move of one resource.
type Transfer struct {
	URN         string // of the resource where it is now
	Type, ID    string // the parts of the URN
	FromOrgID   string
	ToOrgID     string
	Force       bool   // also when the service would ask to wait, where it allows that
	Reason      string // for the events; 255 characters at most
	RequestedBy string // the subject of the token
	// Body is the request as it was sent: a type of resource may take more fields.
	Body json.RawMessage
}

// TransferResult is what a transfer did.
type TransferResult struct {
	// NewID is the id of the resource in its new org; the id it had when empty.
	NewID string
	// More is added to the answer: what a type of resource tells about its transfer.
	More map[string]any
}

// refuse answers a request that a provider did not serve: with its refusal, when the
// operation has that status, and with 500 otherwise.
func (s *server) refuse(w http.ResponseWriter, action, orgID string, err error, statuses ...int) {
	var refusal *Refusal
	if errors.As(err, &refusal) && refusal.Code != "" &&
		(refusal.Status == http.StatusNotImplemented || slices.Contains(statuses, refusal.Status)) {
		writeProblem(w, refusal.Status, refusal.Code, refusal.Field, refusal.Message)
		return
	}
	s.storeError(w, action, orgID, err)
}
