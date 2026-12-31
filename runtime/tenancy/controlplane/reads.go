package controlplane

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/events"
	"github.com/appsome/ix/runtime/tenancy"
)

// subject is who asks: the service of the platform.
func subject(r *http.Request) string {
	if p, ok := auth.PrincipalFrom(r.Context()); ok {
		return p.Subject
	}
	return ""
}

// tenant reads the tenant of the path, for a call about its data. It answers the
// request and returns false when there is none, or when it is being purged or is
// purged: such a tenant is answered like one that is not there.
func (s *server) tenant(w http.ResponseWriter, r *http.Request) (tenancy.Tenant, bool) {
	id, ok := orgID(w, r)
	if !ok {
		return tenancy.Tenant{}, false
	}
	t, err := s.Tenants.Get(r.Context(), id)
	switch {
	case errors.Is(err, tenancy.ErrNotFound), err == nil && t.Status.Gone():
		writeError(w, http.StatusNotFound, codeTenantNotFound)
		return tenancy.Tenant{}, false
	case err != nil:
		s.storeError(w, "get tenant", id, err)
		return tenancy.Tenant{}, false
	}
	return t, true
}

// limit reads the parameter "limit". It answers the request and returns false when
// it is no number from 1 to most.
func limit(w http.ResponseWriter, q url.Values, most, otherwise int) (int, bool) {
	if !q.Has("limit") {
		return otherwise, true
	}
	n, err := strconv.Atoi(q.Get("limit"))
	if err != nil || n < 1 || n > most {
		writeInvalid(w, "limit", "must be a number from 1 to "+strconv.Itoa(most))
		return 0, false
	}
	return n, true
}

// orTime is the time that a provider gave, in UTC, and otherwise when it is zero.
func orTime(t, otherwise time.Time) time.Time {
	if t.IsZero() {
		t = otherwise
	}
	return t.UTC()
}

type inventory struct {
	OrgID      string          `json:"org_id"`
	Type       string          `json:"type"`
	AsOf       time.Time       `json:"as_of"`
	Count      int64           `json:"count"`
	Items      []inventoryItem `json:"items"`
	NextCursor *string         `json:"next_cursor"`
}

type inventoryItem struct {
	ID    string            `json:"id"`
	URN   string            `json:"urn"`
	Attrs map[string]string `json:"attrs"`
}

// getInventory lists the resources of a tenant that the token reaches.
func (s *server) getInventory(w http.ResponseWriter, r *http.Request) {
	t, ok := s.tenant(w, r)
	if !ok {
		return
	}
	switch reached, err := s.scope.InScope(r.Context(), t.OrgID); {
	case err != nil:
		s.storeError(w, "inventory", t.OrgID, err)
		return
	case !reached:
		writeError(w, http.StatusNotFound, codeTenantNotFound)
		return
	}
	params := r.URL.Query()
	q := InventoryQuery{Type: params.Get("type"), Cursor: params.Get("cursor")}
	if !slices.Contains(s.Manifest.Resources, q.Type) {
		writeInvalid(w, "type", "must be one of the resources of the manifest")
		return
	}
	switch params.Get("include_inactive") {
	case "", "false":
	case "true":
		q.IncludeInactive = true
	default:
		writeInvalid(w, "include_inactive", "must be true or false")
		return
	}
	if q.Limit, ok = limit(w, params, 5000, 1000); !ok {
		return
	}
	asked := time.Now()
	page, err := s.Inventory.Inventory(r.Context(), t.OrgID, q)
	if err != nil {
		s.refuse(w, "inventory", t.OrgID, err, http.StatusBadRequest, http.StatusNotFound)
		return
	}
	answer := inventory{
		OrgID: t.OrgID, Type: q.Type, AsOf: orTime(page.AsOf, asked), Count: page.Count,
		Items: make([]inventoryItem, len(page.Items)),
	}
	for i, item := range page.Items {
		answer.Items[i] = inventoryItem{item.ID, events.URN(s.Manifest.Product, t.OrgID, q.Type, item.ID), item.Attrs}
		if item.Attrs == nil {
			answer.Items[i].Attrs = map[string]string{}
		}
	}
	if page.NextCursor != "" {
		answer.NextCursor = &page.NextCursor
	}
	s.writeJSON(w, http.StatusOK, answer)
}

type usageReport struct {
	Meter    string     `json:"meter"`
	Date     string     `json:"date"`
	Complete bool       `json:"complete"`
	AsOf     time.Time  `json:"as_of"`
	Rows     []usageRow `json:"rows"`
}

type usageRow struct {
	OrgID      string         `json:"org_id"`
	SubjectKey string         `json:"subject_key"`
	Quantity   int64          `json:"quantity"`
	Attrs      map[string]any `json:"attrs"`
}

// getTenantUsage answers with the usage facts of one meter and one UTC day.
func (s *server) getTenantUsage(w http.ResponseWriter, r *http.Request) {
	t, ok := s.tenant(w, r)
	if !ok {
		return
	}
	params := r.URL.Query()
	meter, date := params.Get("meter"), params.Get("date")
	switch {
	case meter == "":
		writeInvalid(w, "meter", "is required")
		return
	case !slices.ContainsFunc(s.Manifest.Meters, func(m Meter) bool { return m.Key == meter }):
		writeProblem(w, http.StatusBadRequest, "unknown_meter", "meter", "must be the key of a meter of the manifest")
		return
	}
	day, err := time.Parse(time.DateOnly, date)
	if err != nil {
		writeInvalid(w, "date", "must be a day, YYYY-MM-DD")
		return
	}
	asked := time.Now().UTC()
	today := time.Date(asked.Year(), asked.Month(), asked.Day(), 0, 0, 0, 0, time.UTC)
	if day.After(today) {
		writeProblem(w, http.StatusBadRequest, "future_date", "date", "must not be after today (UTC)")
		return
	}
	report, err := s.Usage.Usage(r.Context(), t.OrgID, meter, day)
	if err != nil {
		s.refuse(w, "usage", t.OrgID, err, http.StatusBadRequest, http.StatusNotFound, http.StatusGone)
		return
	}
	answer := usageReport{
		Meter: meter, Date: date, Complete: report.Complete && day.Before(today),
		AsOf: orTime(report.AsOf, asked), Rows: make([]usageRow, len(report.Rows)),
	}
	for i, row := range report.Rows {
		answer.Rows[i] = usageRow{t.OrgID, row.SubjectKey, row.Quantity, row.Attrs}
		if row.Attrs == nil {
			answer.Rows[i].Attrs = map[string]any{}
		}
	}
	// The same facts give the same answer, byte for byte.
	slices.SortStableFunc(answer.Rows, func(a, b usageRow) int { return strings.Compare(a.SubjectKey, b.SubjectKey) })
	s.writeJSON(w, http.StatusOK, answer)
}

type eventPage struct {
	Events     []events.CloudEvent `json:"events"`
	NextCursor string              `json:"next_cursor"`
}

// listEvents replays the events of the orgs that the token reaches. An event is the
// JSON that was published: the envelope is made as the relay makes it.
func (s *server) listEvents(w http.ResponseWriter, r *http.Request) {
	params := r.URL.Query()
	replay := events.Replay{}
	if params.Has("after") {
		after, err := strconv.ParseUint(params.Get("after"), 10, 63)
		if err != nil {
			writeInvalid(w, "after", "must be a decimal number, the next_cursor of a page")
			return
		}
		replay.After = int64(after)
	}
	var ok bool
	if replay.Limit, ok = limit(w, params, 1000, 100); !ok {
		return
	}
	for _, name := range params["type"] {
		// The full name of a type starts with the product, the short one does not. A
		// name that starts with the product can be the full name of one type and the
		// short name of another: it asks for both.
		short, full := strings.CutPrefix(name, s.Manifest.Product+".")
		if !events.ValidType(short) {
			writeInvalid(w, "type", "must be the name of a type of event")
			return
		}
		if replay.Types = append(replay.Types, short); full {
			replay.Types = append(replay.Types, name)
		}
	}
	page := eventPage{Events: []events.CloudEvent{}, NextCursor: strconv.FormatInt(replay.After, 10)}
	orgs, err := s.scope.OrgIDs(r.Context())
	if err != nil {
		s.storeError(w, "list events", "", err)
		return
	}
	if len(orgs) == 0 {
		// The token has no org: there is nothing that it reaches. A replay without
		// orgs would be one of all of them.
		s.writeJSON(w, http.StatusOK, page)
		return
	}
	replay.OrgIDs = orgs
	published, next, err := s.Events.ListPublished(r.Context(), replay)
	if err != nil {
		s.refuse(w, "list events", "", err, http.StatusBadRequest)
		return
	}
	// The cursor never goes back, and never stays before an event of the page.
	next = max(next, replay.After)
	for _, e := range published {
		page.Events = append(page.Events, events.Envelope(s.Manifest.Product, e.Event))
		next = max(next, e.Seq)
	}
	page.NextCursor = strconv.FormatInt(next, 10)
	s.writeJSON(w, http.StatusOK, page)
}
