package controlplane

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/appsome/ix/runtime/events"
	"github.com/appsome/ix/runtime/tenancy"
)

const (
	maxArchiveReason  = 500
	maxTransferReason = 255
	maxRetainYears    = 30
)

// body reads the JSON object of a request into doc, and returns it as it was sent. A
// request without a body leaves doc as it is. It answers the request and returns
// false when the body is too large, is no JSON object, or has a field that doc does
// not have.
func body(w http.ResponseWriter, r *http.Request, doc any, open bool) (json.RawMessage, bool) {
	raw, ok := readBody(w, r)
	if !ok {
		return nil, false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, true
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if !open {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(doc); err != nil {
		var wrongType *json.UnmarshalTypeError
		if !errors.As(err, &wrongType) && strings.Contains(err.Error(), "unknown field") {
			writeInvalid(w, "body", "has a field that this request does not have")
			return nil, false
		}
		writeInvalid(w, jsonField("", err), jsonReason(err))
		return nil, false
	}
	// More says no before a "}" or a "]" that is left over: only the end is the end.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		writeInvalid(w, "body", "must be one JSON document")
		return nil, false
	}
	return raw, true
}

// job answers with the job of a provider. The org is that of the request, and the
// times are in UTC.
func (s *server) job(w http.ResponseWriter, status int, orgID string, job DataJob) {
	job.OrgID = orgID
	for _, t := range []*time.Time{&job.CreatedAt, &job.StartedAt, &job.CompletedAt, &job.RetainUntil, &job.DownloadExpiresAt} {
		*t = t.UTC()
	}
	s.writeJSON(w, status, job)
}

// exportTenant asks for an export of the data of a tenant, whatever its status.
func (s *server) exportTenant(w http.ResponseWriter, r *http.Request) {
	t, ok := s.tenant(w, r)
	if !ok {
		return
	}
	var doc struct {
		Unmasked bool `json:"unmasked"`
	}
	if _, ok := body(w, r, &doc, false); !ok {
		return
	}
	job, err := s.DataJobs.Export(r.Context(), t.OrgID, ExportRequest{Unmasked: doc.Unmasked, RequestedBy: subject(r)})
	if err != nil {
		s.refuse(w, "export", t.OrgID, err, http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusServiceUnavailable)
		return
	}
	s.Logger.Info("control plane: asked for an export", "org", t.OrgID, "by", subject(r), "job", job.ID, "unmasked", doc.Unmasked)
	s.job(w, http.StatusAccepted, t.OrgID, job)
}

// archiveTenant asks for the archive of a tenant that is cancelled.
func (s *server) archiveTenant(w http.ResponseWriter, r *http.Request) {
	t, ok := s.tenant(w, r)
	if !ok {
		return
	}
	var doc struct {
		RetainUntil *string `json:"retain_until"`
		Reason      string  `json:"reason"`
	}
	if _, ok := body(w, r, &doc, false); !ok {
		return
	}
	req := ArchiveRequest{Reason: doc.Reason, RequestedBy: subject(r)}
	if utf8.RuneCountInString(doc.Reason) > maxArchiveReason {
		writeProblem(w, http.StatusUnprocessableEntity, codeInvalidField, "reason", "must have 500 characters at most")
		return
	}
	if doc.RetainUntil != nil {
		day, err := time.Parse(time.DateOnly, *doc.RetainUntil)
		now := time.Now().UTC()
		switch {
		case err != nil:
			writeProblem(w, http.StatusUnprocessableEntity, codeInvalidField, "retain_until", "must be a day, YYYY-MM-DD")
			return
		case !day.After(now) || day.After(now.AddDate(maxRetainYears, 0, 0)):
			writeProblem(w, http.StatusUnprocessableEntity, codeInvalidField, "retain_until", "must be a day in the future, 30 years from now at most")
			return
		}
		// The archive is kept until the end of the day.
		req.RetainUntil = day.AddDate(0, 0, 1)
	}
	if t.Status != tenancy.StatusCancelled {
		writeProblem(w, http.StatusConflict, codeNotCancelled, "", "only a cancelled tenant is archived")
		return
	}
	job, err := s.DataJobs.Archive(r.Context(), t.OrgID, req)
	if err != nil {
		s.refuse(w, "archive", t.OrgID, err, http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusServiceUnavailable)
		return
	}
	s.Logger.Info("control plane: asked for an archive", "org", t.OrgID, "by", subject(r), "job", job.ID)
	s.job(w, http.StatusAccepted, t.OrgID, job)
}

// getTenantDataJob reads a job, also that of a tenant that is purged.
func (s *server) getTenantDataJob(w http.ResponseWriter, r *http.Request) {
	id, ok := orgID(w, r)
	if !ok {
		return
	}
	jobID, err := tenancy.CanonicalOrgID(chi.URLParam(r, "jobId"))
	if err != nil {
		writeInvalid(w, "job_id", "must be a UUID")
		return
	}
	switch _, err := s.Tenants.Get(r.Context(), id); {
	case errors.Is(err, tenancy.ErrNotFound):
		writeError(w, http.StatusNotFound, codeTenantNotFound)
		return
	case err != nil:
		s.storeError(w, "get tenant", id, err)
		return
	}
	job, err := s.DataJobs.Job(r.Context(), id, jobID)
	if err != nil {
		s.refuse(w, "get job", id, err, http.StatusNotFound)
		return
	}
	s.job(w, http.StatusOK, id, job)
}

// purgeTenant asks for the job that deletes the data of a cancelled tenant. The
// store marks the tenant as being purged when the provider took the job, and keeps
// its status as it is while the provider is asked: a tenant that is being purged
// cannot be resumed.
func (s *server) purgeTenant(w http.ResponseWriter, r *http.Request) {
	id, ok := orgID(w, r)
	if !ok {
		return
	}
	if r.URL.Query().Get("mode") != "purge" {
		writeInvalid(w, "mode", "must be purge")
		return
	}
	var job DataJob
	var refused error // of the provider: it may wrap an error that means something else from the store
	err := s.Tenants.Purge(r.Context(), id, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		job, refused = s.DataJobs.Purge(ctx, tx, id, subject(r))
		return job.Status == JobSucceeded, refused
	})
	switch {
	case refused != nil:
		s.refuse(w, "purge", id, refused, http.StatusConflict)
	case errors.Is(err, tenancy.ErrNotFound):
		writeError(w, http.StatusNotFound, codeTenantNotFound)
	case errors.Is(err, tenancy.ErrNotCancelled):
		writeProblem(w, http.StatusConflict, codeNotCancelled, "", "only a cancelled tenant is purged")
	case err != nil:
		s.storeError(w, "purge", id, err)
	case job.Status == JobSucceeded:
		s.Logger.Info("control plane: the tenant is purged", "org", id, "by", subject(r), "job", job.ID)
		s.job(w, http.StatusOK, id, job)
	default:
		s.Logger.Info("control plane: asked for the purge", "org", id, "by", subject(r), "job", job.ID)
		s.job(w, http.StatusAccepted, id, job)
	}
}

// transferResource moves a resource to another tenant. The path is
// "/resources/<urn>:transfer"; the URN has colons and a slash of its own.
func (s *server) transferResource(w http.ResponseWriter, r *http.Request) {
	urn, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, BasePath+"/resources/"), ":transfer")
	if !ok {
		writeError(w, http.StatusNotFound, codeNotFound)
		return
	}
	product, from, kind, id, err := events.ParseURN(urn)
	if err == nil && product == s.Manifest.Product {
		from, err = tenancy.CanonicalOrgID(from)
	}
	if err != nil || product != s.Manifest.Product {
		writeInvalid(w, "urn", "must be urn:"+s.Manifest.Product+":<org_id>:<type>/<id>")
		return
	}
	// With the id of the org as it is stored, whatever case the caller wrote it in.
	urn = events.URN(product, from, kind, id)
	var doc struct {
		ToOrgID string `json:"to_org_id"`
		Force   bool   `json:"force"`
		Reason  string `json:"reason"`
	}
	raw, ok := body(w, r, &doc, true)
	if !ok {
		return
	}
	to, err := tenancy.CanonicalOrgID(doc.ToOrgID)
	switch {
	case err != nil:
		writeInvalid(w, "to_org_id", "must be the UUID of an org")
		return
	case utf8.RuneCountInString(doc.Reason) > maxTransferReason:
		writeInvalid(w, "reason", "must have 255 characters at most")
		return
	case !slices.Contains(s.Manifest.Resources, kind):
		writeProblem(w, http.StatusUnprocessableEntity, codeUnsupportedType, "urn", "is not a type of resource of the manifest")
		return
	case to == from:
		writeProblem(w, http.StatusUnprocessableEntity, codeInvalidField, "to_org_id", "is the org of the resource")
		return
	}
	// A resource of an org that is no tenant, or of one that is being purged, is none.
	switch owner, err := s.Tenants.Get(r.Context(), from); {
	case errors.Is(err, tenancy.ErrNotFound), err == nil && owner.Status.Gone():
		writeError(w, http.StatusNotFound, codeResourceNotFound)
		return
	case err != nil:
		s.storeError(w, "get tenant", from, err)
		return
	}
	switch target, err := s.Tenants.Get(r.Context(), to); {
	case errors.Is(err, tenancy.ErrNotFound), err == nil && target.Status != tenancy.StatusActive:
		writeProblem(w, http.StatusConflict, codeTargetNotActive, "to_org_id", "must be an active tenant of the service")
		return
	case err != nil:
		s.storeError(w, "get tenant", to, err)
		return
	}
	res, err := s.Transfers.Transfer(r.Context(), Transfer{
		URN: urn, Type: kind, ID: id, FromOrgID: from, ToOrgID: to,
		Force: doc.Force, Reason: doc.Reason, RequestedBy: subject(r), Body: raw,
	})
	var limit *tenancy.LimitExceededError
	switch {
	case errors.As(err, &limit):
		writeProblem(w, http.StatusConflict, "entitlement_exceeded", "", limit.Error())
		return
	case errors.Is(err, tenancy.ErrTenantSuspended):
		// The status changed after the look above.
		writeProblem(w, http.StatusConflict, codeTargetNotActive, "to_org_id", "must be an active tenant of the service")
		return
	case err != nil:
		s.refuse(w, "transfer", from, err, http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity)
		return
	}
	answer := map[string]any{}
	maps.Copy(answer, res.More)
	answer["urn"] = urn
	answer["new_urn"] = events.URN(product, to, kind, cmp.Or(res.NewID, id))
	answer["from_org_id"], answer["to_org_id"] = from, to
	s.Logger.Info("control plane: transferred", "urn", urn, "to", to, "by", subject(r))
	s.writeJSON(w, http.StatusOK, answer)
}
