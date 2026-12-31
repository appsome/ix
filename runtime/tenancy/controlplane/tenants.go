package controlplane

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/tenancy"
)

// tenantDocument is the body of a put. Parties, entitlements and config are kept as
// they were sent.
type tenantDocument struct {
	Version      *int64          `json:"version"`
	Path         string          `json:"path"`
	ParentID     *string         `json:"parent_id"`
	Slug         string          `json:"slug"`
	OrgKey       string          `json:"org_key"`
	Hostnames    []string        `json:"hostnames"`
	Parties      json.RawMessage `json:"parties"`
	Entitlements json.RawMessage `json:"entitlements"`
	Config       json.RawMessage `json:"config"`
}

type tenantState struct {
	OrgID               string         `json:"org_id"`
	Status              tenancy.Status `json:"status"`
	Version             int64          `json:"version"`
	EntitlementsVersion int64          `json:"entitlements_version"`
	ConfigVersion       int64          `json:"config_version"`
	UpdatedAt           time.Time      `json:"updated_at"`
}

func stateOf(t tenancy.Tenant) tenantState {
	return tenantState{t.OrgID, t.Status, t.Version, t.EntitlementsVersion, t.ConfigVersion, t.UpdatedAt.UTC()}
}

// orgID reads the org of the path. Only the form of 36 characters is an org id. It
// answers the request and returns false when it is none.
func orgID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, err := tenancy.CanonicalOrgID(chi.URLParam(r, "orgId"))
	if err != nil {
		writeInvalid(w, "org_id", "must be a UUID")
		return "", false
	}
	return id, true
}

// putTenant creates the tenant or updates it. Nothing reaches the store before the
// whole document was checked.
func (s *server) putTenant(w http.ResponseWriter, r *http.Request) {
	id, ok := orgID(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, codeTooLarge)
			return
		}
		writeInvalid(w, "body", "cannot be read")
		return
	}
	var doc tenantDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		writeInvalid(w, jsonField("", err), jsonReason(err))
		return
	}
	in := tenancy.PutInput{Path: doc.Path, Slug: doc.Slug, OrgKey: doc.OrgKey, Hostnames: doc.Hostnames}
	if doc.Version != nil {
		if in.Version = *doc.Version; in.Version < 0 {
			writeInvalid(w, "version", "must not be negative")
			return
		}
	}
	if doc.ParentID != nil {
		// "" is no parent for the store, and a parent that was sent must be one.
		if in.ParentID = *doc.ParentID; in.ParentID == "" {
			writeInvalid(w, "parent_id", "must be a UUID")
			return
		}
	}
	if !isNull(doc.Parties) {
		var parties []map[string]json.RawMessage
		if err := json.Unmarshal(doc.Parties, &parties); err != nil {
			writeInvalid(w, "parties", "must be a list of JSON objects")
			return
		}
		in.Parties = doc.Parties
	}
	var field, reason string
	if in.EntitlementsVersion, in.Entitlements, field, reason = versioned("entitlements", doc.Entitlements); field != "" {
		writeInvalid(w, field, reason)
		return
	}
	if in.ConfigVersion, in.Config, field, reason = versioned("config", doc.Config); field != "" {
		writeInvalid(w, field, reason)
		return
	}
	if in.Config != nil {
		// Also a config that is older than the stored one, which the store ignores.
		if details := s.configProblems(in.Config); len(details) > 0 {
			s.writeJSON(w, http.StatusBadRequest, problem{
				Status: http.StatusText(http.StatusBadRequest), Error: codeInvalidConfig,
				Field: details[0].Field, Message: details[0].Message, Details: details,
			})
			return
		}
	}
	if in.Entitlements != nil {
		// What is stored must be what an Enforcer can read.
		if _, err := tenancy.ParseEntitlements(in.Entitlements); err != nil {
			writeInvalid(w, jsonField("entitlements", err), jsonReason(err))
			return
		}
		// An entitlement document that names an org was made for that org.
		var owner struct {
			OrgID *string `json:"org_id"`
		}
		if err := json.Unmarshal(in.Entitlements, &owner); err != nil {
			writeInvalid(w, jsonField("entitlements", err), jsonReason(err))
			return
		}
		if owner.OrgID != nil {
			if org, err := tenancy.CanonicalOrgID(*owner.OrgID); err != nil || org != id {
				writeInvalid(w, "entitlements.org_id", "must be the org of the tenant")
				return
			}
		}
	}

	res, err := s.Tenants.Put(r.Context(), id, in)
	var invalid *tenancy.InvalidError
	switch {
	case errors.As(err, &invalid):
		writeInvalid(w, invalid.Field, invalid.Reason)
	case errors.Is(err, tenancy.ErrGone):
		writeProblem(w, http.StatusConflict, codeTenantPurged, "", "the tenant is being purged or is purged: it is not provisioned again")
	case errors.Is(err, tenancy.ErrImmutable):
		writeError(w, http.StatusConflict, codeImmutableField)
	case errors.Is(err, tenancy.ErrConflict):
		writeError(w, http.StatusConflict, codeConflict)
	case err != nil:
		s.storeError(w, "put tenant", id, err)
	default:
		s.wrote(r, "put", res.Tenant)
		s.writeJSON(w, http.StatusOK, stateOf(res.Tenant))
	}
}

// wrote notes which service changed a tenant, and what the tenant is like then.
func (s *server) wrote(r *http.Request, action string, t tenancy.Tenant) {
	by := ""
	if p, ok := auth.PrincipalFrom(r.Context()); ok {
		by = p.Subject
	}
	s.Logger.Info("control plane: "+action, "org", t.OrgID, "by", by, "status", t.Status, "version", t.Version)
}

func isNull(doc json.RawMessage) bool {
	return len(doc) == 0 || string(bytes.TrimSpace(doc)) == "null"
}

// versioned checks a document that is stored as the platform sent it: a JSON object
// with a version that is not negative. A document that was not sent is nil. It
// returns the field that is not valid and why, or "".
func versioned(name string, doc json.RawMessage) (version int64, _ json.RawMessage, field, reason string) {
	if isNull(doc) {
		return 0, nil, "", ""
	}
	var header struct {
		Version *int64 `json:"version"`
	}
	switch err := json.Unmarshal(doc, &header); {
	case err != nil:
		return 0, nil, jsonField(name, err), jsonReason(err)
	case header.Version == nil:
		return 0, nil, name + ".version", "is required"
	case *header.Version < 0:
		return 0, nil, name + ".version", "must not be negative"
	}
	return *header.Version, doc, "", ""
}

// jsonField turns an error of the JSON decoder into the field that is not valid.
// parent is where the decoded document is in the request, "" for the body itself.
func jsonField(parent string, err error) string {
	var wrongType *json.UnmarshalTypeError
	switch {
	case errors.As(err, &wrongType) && parent != "" && wrongType.Field != "":
		return parent + "." + wrongType.Field
	case errors.As(err, &wrongType) && wrongType.Field != "":
		return wrongType.Field
	case parent != "":
		return parent
	}
	return "body"
}

func jsonReason(err error) string {
	var wrongType *json.UnmarshalTypeError
	if errors.As(err, &wrongType) {
		return "has the wrong JSON type"
	}
	return "must be a JSON document"
}

// setStatus answers a tenant that is being purged or is purged like one that is not
// there: the store changes nothing.
func (s *server) setStatus(status tenancy.Status) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := orgID(w, r)
		if !ok {
			return
		}
		switch t, err := s.Tenants.SetStatus(r.Context(), id, status); {
		case errors.Is(err, tenancy.ErrNotFound):
			writeError(w, http.StatusNotFound, codeTenantNotFound)
		case err != nil:
			s.storeError(w, "set tenant status", id, err)
		default:
			s.wrote(r, "asked for the status "+string(status), t)
			s.writeJSON(w, http.StatusOK, stateOf(t))
		}
	}
}

// getEntitlements returns the entitlement document that is stored, so that the
// platform can compare it with what it sent.
func (s *server) getEntitlements(w http.ResponseWriter, r *http.Request) {
	id, ok := orgID(w, r)
	if !ok {
		return
	}
	t, err := s.Tenants.Get(r.Context(), id)
	switch {
	case errors.Is(err, tenancy.ErrNotFound), err == nil && t.Status.Gone():
		writeError(w, http.StatusNotFound, codeTenantNotFound)
		return
	case err != nil:
		s.storeError(w, "get tenant", id, err)
		return
	}
	etag := `"` + strconv.FormatInt(t.EntitlementsVersion, 10) + `"`
	w.Header().Set("ETag", etag)
	if etagMatches(r.Header.Values("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	doc := t.Entitlements
	if isNull(doc) || string(doc) == "{}" {
		// A tenant that never got entitlements: the document has a version all the same.
		doc = json.RawMessage(`{"version":0}`)
	}
	write(w, http.StatusOK, doc)
}

// etagMatches reports whether one of the entity tags of If-None-Match is the entity
// tag of what is stored. Weak and strong tags are the same here.
func etagMatches(headers []string, etag string) bool {
	for _, header := range headers {
		for _, candidate := range strings.Split(header, ",") {
			candidate = strings.TrimSpace(candidate)
			if candidate == "*" || strings.TrimPrefix(candidate, "W/") == etag {
				return true
			}
		}
	}
	return false
}

// storeError answers a request that the store failed. What the store said only goes
// to the log.
func (s *server) storeError(w http.ResponseWriter, action, orgID string, err error) {
	s.Logger.Error("control plane: "+action, "org", orgID, "error", err)
	writeError(w, http.StatusInternalServerError, codeInternal)
}
