package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/events"
	"github.com/appsome/ix/runtime/tenancy"
)

const (
	parent = "11111111-2222-4333-8444-555555555555" // the org above org
	other  = "99999999-8888-4777-8666-555555555555"
	jobID  = "0a0a0a0a-1b1b-4c2c-8d3d-4e4e4e4e4e4e"
)

// service is every provider at once: it answers with what a test put in it, and notes
// what it was asked.
type service struct {
	err   error // what every provider answers with, when set
	calls int

	inventoryQuery InventoryQuery
	page           InventoryPage
	meter          string
	day            time.Time
	report         UsageReport
	export         ExportRequest
	archive        ArchiveRequest
	job            DataJob
	asked          string // the org of the last call
	replay         events.Replay
	published      []events.Published
	next           int64 // where the log says to go on from
	transfer       Transfer
	result         TransferResult
}

func (f *service) Inventory(_ context.Context, orgID string, q InventoryQuery) (InventoryPage, error) {
	f.calls++
	f.asked, f.inventoryQuery = orgID, q
	return f.page, f.err
}

func (f *service) Usage(_ context.Context, orgID, meter string, day time.Time) (UsageReport, error) {
	f.calls++
	f.asked, f.meter, f.day = orgID, meter, day
	return f.report, f.err
}

func (f *service) Export(_ context.Context, orgID string, req ExportRequest) (DataJob, error) {
	f.calls++
	f.asked, f.export = orgID, req
	return f.job, f.err
}

func (f *service) Archive(_ context.Context, orgID string, req ArchiveRequest) (DataJob, error) {
	f.calls++
	f.asked, f.archive = orgID, req
	return f.job, f.err
}

func (f *service) Purge(_ context.Context, _ *sql.Tx, orgID, requestedBy string) (DataJob, error) {
	f.calls++
	f.asked, f.job.RequestedBy = orgID, requestedBy
	return f.job, f.err
}

func (f *service) Job(_ context.Context, orgID, id string) (DataJob, error) {
	f.calls++
	f.asked, f.job.ID = orgID, id
	return f.job, f.err
}

func (f *service) ListPublished(_ context.Context, replay events.Replay) ([]events.Published, int64, error) {
	f.calls++
	f.replay = replay
	return f.published, f.next, f.err
}

func (f *service) Transfer(_ context.Context, t Transfer) (TransferResult, error) {
	f.calls++
	f.transfer = t
	return f.result, f.err
}

// newService is a control plane with every provider, and the token of a service that
// reaches the org of the tests: its org is the one above, with the scope subtree.
func newService(t *testing.T) (*plane, *service) {
	t.Helper()
	f := &service{job: DataJob{ID: jobID, Kind: JobExport, Status: JobQueued, RequestedBy: "svc:console", CreatedAt: time.Now()}}
	p := newPlaneWith(t, Providers{Inventory: f, Usage: f, DataJobs: f, Events: f, Transfers: f}, nil)
	p.tenants.below = []string{org}
	p.token = p.platform.Token(t, auth.SignRequest{
		Subject: "svc:console", Audience: audience, OrgID: parent, OrgScope: auth.OrgScopeSubtree, Perms: []string{"billing.tenant.manage"},
	})
	return p, f
}

// refused checks that a request is answered without a call of a provider.
func (p *plane) refused(f *service, method, path, body string, status int, code, field string) {
	p.t.Helper()
	before := f.calls
	p.expect(method, path, body, status, code, field)
	if f.calls != before {
		p.t.Fatalf("%s %s %s reached the provider", method, path, body)
	}
}

func TestInventory(t *testing.T) {
	p, f := newService(t)
	path := "/tenants/" + org + "/inventory"
	f.page = InventoryPage{Count: 3, NextCursor: "c2", Items: []InventoryItem{{ID: "7", Attrs: map[string]string{"state": "open"}}, {ID: "8/a"}}}
	doc := p.expect("GET", path+"?type=invoice", "", 200, "", "")
	items, _ := doc["items"].([]any)
	if doc["org_id"] != org || doc["type"] != "invoice" || doc["count"] != float64(3) || doc["next_cursor"] != "c2" || len(items) != 2 ||
		fmt.Sprint(items[0]) != "map[attrs:map[state:open] id:7 urn:urn:billing:"+org+":invoice/7]" ||
		fmt.Sprint(items[1]) != "map[attrs:map[] id:8/a urn:urn:billing:"+org+":invoice/8/a]" {
		t.Fatalf("the inventory: %v", doc)
	}
	if asOf, err := time.Parse(time.RFC3339, str(doc["as_of"])); err != nil || time.Since(asOf) > time.Minute {
		t.Errorf("as_of is %v", doc["as_of"])
	}
	if want := (InventoryQuery{Type: "invoice", Limit: 1000}); f.inventoryQuery != want || f.asked != org {
		t.Errorf("the provider was asked %+v of %s", f.inventoryQuery, f.asked)
	}

	// The last page has no cursor, and no items is an empty list.
	f.page = InventoryPage{AsOf: time.Date(2026, 3, 1, 12, 0, 0, 0, time.FixedZone("", 3600))}
	doc = p.expect("GET", path+"?type=invoice&include_inactive=true&limit=5000&cursor=c2", "", 200, "", "")
	if got, ok := doc["next_cursor"]; !ok || got != nil || fmt.Sprint(doc["items"]) != "[]" || doc["as_of"] != "2026-03-01T11:00:00Z" {
		t.Fatalf("the last page: %v", doc)
	}
	if want := (InventoryQuery{Type: "invoice", IncludeInactive: true, Limit: 5000, Cursor: "c2"}); f.inventoryQuery != want {
		t.Errorf("the provider was asked %+v", f.inventoryQuery)
	}

	for _, tc := range [][2]string{
		{"", "type"}, {"?type=seat", "type"}, {"?type=invoice&include_inactive=yes", "include_inactive"},
		{"?type=invoice&limit=0", "limit"}, {"?type=invoice&limit=5001", "limit"}, {"?type=invoice&limit=ten", "limit"}, {"?type=invoice&limit=", "limit"},
	} {
		p.refused(f, "GET", path+tc[0], "", 400, "invalid_field", tc[1])
	}
	p.refused(f, "GET", "/tenants/nobody/inventory?type=invoice", "", 400, "invalid_field", "org_id")

	// What the provider refuses is answered, when the operation has that status.
	f.err = fmt.Errorf("page: %w", ErrInvalidCursor)
	p.expect("GET", path+"?type=invoice&cursor=x", "", 400, "invalid_field", "cursor")
	f.err = &Refusal{Status: 409, Code: "busy"}
	p.expect("GET", path+"?type=invoice", "", 500, "internal_error", "")
	f.err = &Refusal{Status: 404}
	p.expect("GET", path+"?type=invoice", "", 500, "internal_error", "")
	f.err = ErrNotOffered
	p.expect("GET", path+"?type=invoice", "", 501, "not_implemented", "")
	f.err = errors.New("pq: connection refused by 10.0.0.5")
	if doc := p.expect("GET", path+"?type=invoice", "", 500, "internal_error", ""); strings.Contains(fmt.Sprint(doc), "10.0.0.5") || !strings.Contains(p.log.String(), "10.0.0.5") {
		t.Errorf("the error of a provider: %v; the log: %s", doc, p.log)
	}
	f.err = nil

	// Only a tenant that the token reaches, and that is not being purged.
	p.tenants.below = []string{other}
	p.refused(f, "GET", path+"?type=invoice", "", 404, "tenant_not_found", "")
	p.tenants.below = []string{org}
	reached := p.token
	p.token = p.platform.ServiceToken(t, audience, "console", "billing.tenant.manage")
	p.refused(f, "GET", path+"?type=invoice", "", 404, "tenant_not_found", "")
	p.token = p.platform.Token(t, auth.SignRequest{Subject: "svc:console", Audience: audience, OrgID: org, Perms: []string{"billing.tenant.manage"}})
	p.expect("GET", path+"?type=invoice", "", 200, "", "")
	p.token = reached
	p.tenants.tenant.Status = tenancy.StatusPurging
	p.refused(f, "GET", path+"?type=invoice", "", 404, "tenant_not_found", "")
	p.tenants.tenant.Status, p.tenants.err = tenancy.StatusActive, tenancy.ErrNotFound
	p.refused(f, "GET", path+"?type=invoice", "", 404, "tenant_not_found", "")
}

func TestUsage(t *testing.T) {
	p, f := newService(t)
	path := "/tenants/" + org + "/usage?meter=billing.active_seats&date="
	now := time.Now().UTC()
	today, yesterday, tomorrow := now.Format(time.DateOnly), now.AddDate(0, 0, -1).Format(time.DateOnly), now.AddDate(0, 0, 1).Format(time.DateOnly)

	f.report = UsageReport{Complete: true, AsOf: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC), Rows: []UsageRow{
		{SubjectKey: "b", Quantity: 2, Attrs: map[string]any{"plan": "pro"}}, {SubjectKey: "a", Quantity: 1}, {SubjectKey: "B", Quantity: 3},
	}}
	doc := p.expect("GET", path+yesterday, "", 200, "", "")
	rows, _ := doc["rows"].([]any)
	if doc["meter"] != "billing.active_seats" || doc["date"] != yesterday || doc["complete"] != true || doc["as_of"] != "2026-03-01T12:00:00Z" || len(rows) != 3 ||
		fmt.Sprint(rows[0]) != "map[attrs:map[] org_id:"+org+" quantity:3 subject_key:B]" ||
		fmt.Sprint(rows[2]) != "map[attrs:map[plan:pro] org_id:"+org+" quantity:2 subject_key:b]" {
		t.Fatalf("the usage of yesterday: %v", doc)
	}
	if want, _ := time.Parse(time.DateOnly, yesterday); !f.day.Equal(want) || f.day.Location() != time.UTC || f.meter != "billing.active_seats" || f.asked != org {
		t.Errorf("the provider was asked %s of %s on %s", f.meter, f.asked, f.day)
	}
	// Today is never complete, and a day without facts has an empty list.
	f.report = UsageReport{Complete: true}
	if doc := p.expect("GET", path+today, "", 200, "", ""); doc["complete"] != false || fmt.Sprint(doc["rows"]) != "[]" || str(doc["as_of"]) < now.Format("2006-01-02T15:04") {
		t.Fatalf("the usage of today: %v", doc)
	}
	f.report = UsageReport{}
	if doc := p.expect("GET", path+yesterday, "", 200, "", ""); doc["complete"] != false {
		t.Fatalf("a day that the provider calls open: %v", doc)
	}

	usage := "/tenants/" + org + "/usage"
	p.refused(f, "GET", usage+"?date="+today, "", 400, "invalid_field", "meter")
	p.refused(f, "GET", usage+"?meter=billing.invoices&date="+today, "", 400, "unknown_meter", "meter")
	for _, date := range []string{"", "2026-1-5", "yesterday", "2026-02-30", today + "T00:00:00Z"} {
		p.refused(f, "GET", path+date, "", 400, "invalid_field", "date")
	}
	p.refused(f, "GET", path+tomorrow, "", 400, "future_date", "date")
	f.err = ErrExpiredDate
	p.expect("GET", path+"2001-01-01", "", 410, "expired_date", "date")
	f.err = nil

	// A suspended tenant has its facts, one that is being purged has none.
	p.tenants.tenant.Status = tenancy.StatusSuspended
	p.expect("GET", path+today, "", 200, "", "")
	p.tenants.tenant.Status = tenancy.StatusPurged
	p.refused(f, "GET", path+today, "", 404, "tenant_not_found", "")
}

func TestExportArchiveAndJob(t *testing.T) {
	p, f := newService(t)
	export, archive := "/tenants/"+org+":export", "/tenants/"+org+":archive"

	// A job is answered as the provider has it, for the org of the request.
	f.job.OrgID = other
	doc := p.expect("POST", export, "", 202, "", "")
	if doc["id"] != jobID || doc["org_id"] != org || doc["kind"] != "export" || doc["status"] != "queued" || doc["started_at"] != nil || doc["masked"] != nil {
		t.Fatalf("the job: %v", doc)
	}
	if f.export != (ExportRequest{RequestedBy: "svc:console"}) || f.asked != org {
		t.Errorf("the provider was asked %+v of %s", f.export, f.asked)
	}
	p.tenants.tenant.Status = tenancy.StatusSuspended
	p.expect("POST", export, `{"unmasked": true}`, 202, "", "")
	if !f.export.Unmasked || !strings.Contains(p.log.String(), "asked for an export") {
		t.Errorf("an unmasked export: %+v; the log: %s", f.export, p.log)
	}
	p.refused(f, "POST", export, `{"unmasked": "yes"}`, 400, "invalid_field", "unmasked")
	p.refused(f, "POST", export, `{"masked": false}`, 400, "invalid_field", "body")
	p.refused(f, "POST", export, `[`, 400, "invalid_field", "body")
	for _, more := range []string{`{} {}`, `{}}`, `{"unmasked": true}]`, `{} x`} {
		p.refused(f, "POST", export, more, 400, "invalid_field", "body")
	}
	p.refused(f, "POST", export, `{"unmasked": true, "pad": "`+strings.Repeat("x", maxBodyBytes)+`"}`, 413, "too_large", "")
	f.err = &Refusal{Status: 403, Code: "unmasked_forbidden", Field: "unmasked", Message: "needs billing.export.unmasked"}
	if doc := p.expect("POST", export, `{"unmasked": true}`, 403, "unmasked_forbidden", "unmasked"); doc["message"] != "needs billing.export.unmasked" {
		t.Errorf("the refusal: %v", doc)
	}
	f.err = &Refusal{Status: 503, Code: "export_not_configured"}
	p.expect("POST", export, "", 503, "export_not_configured", "")
	f.err = &Refusal{Status: 422, Code: "invalid_field"}
	p.expect("POST", export, "", 500, "internal_error", "")
	f.err = nil

	// Only a cancelled tenant is archived.
	p.refused(f, "POST", archive, "", 409, "tenant_not_cancelled", "")
	p.tenants.tenant.Status = tenancy.StatusCancelled
	now := time.Now().UTC()
	tomorrow := now.AddDate(0, 0, 1)
	f.job = DataJob{ID: jobID, Kind: JobArchive, Status: JobRunning, RequestedBy: "svc:console", CreatedAt: now, StartedAt: now, Reason: "contract ended"}
	reason := strings.Repeat("ż", 500)
	doc = p.expect("POST", archive, `{"retain_until": "`+tomorrow.Format(time.DateOnly)+`", "reason": "`+reason+`"}`, 202, "", "")
	wantUntil := time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day()+1, 0, 0, 0, 0, time.UTC)
	if doc["kind"] != "archive" || doc["started_at"] == nil || doc["reason"] != "contract ended" || !f.archive.RetainUntil.Equal(wantUntil) ||
		f.archive.Reason != reason || f.archive.RequestedBy != "svc:console" {
		t.Fatalf("the archive: %v, asked as %+v", doc, f.archive)
	}
	// The times of a job are answered in UTC, in whatever zone the provider has them.
	f.job.CreatedAt = time.Date(2030, 1, 1, 2, 0, 0, 0, time.FixedZone("", 7200))
	f.job.RetainUntil = f.job.CreatedAt.AddDate(1, 0, 0)
	if doc := p.expect("POST", archive, `{}`, 202, "", ""); doc["created_at"] != "2030-01-01T00:00:00Z" || doc["retain_until"] != "2031-01-01T00:00:00Z" || doc["completed_at"] != nil {
		t.Errorf("the times of the job: %v", doc)
	}
	if !f.archive.RetainUntil.IsZero() || f.archive.Reason != "" {
		t.Errorf("an archive without wishes was asked as %+v", f.archive)
	}
	p.expect("POST", archive, `{"retain_until": "`+now.AddDate(30, 0, 0).Format(time.DateOnly)+`"}`, 202, "", "")
	for _, until := range []string{now.Format(time.DateOnly), now.AddDate(0, 0, -1).Format(time.DateOnly), now.AddDate(30, 0, 1).Format(time.DateOnly), "2030-13-01", "soon", ""} {
		p.refused(f, "POST", archive, `{"retain_until": "`+until+`"}`, 422, "invalid_field", "retain_until")
	}
	p.refused(f, "POST", archive, `{"reason": "`+reason+`!"}`, 422, "invalid_field", "reason")
	p.refused(f, "POST", archive, `{"retain_until": 2030}`, 400, "invalid_field", "retain_until")
	p.refused(f, "POST", archive, `{"unmasked": true}`, 400, "invalid_field", "body")
	f.err = &Refusal{Status: 409, Code: "archive_in_progress"}
	p.expect("POST", archive, "", 409, "archive_in_progress", "")
	f.err = nil

	// A job is read also when the tenant is purged, and not when there is none.
	job := "/tenants/" + org + "/jobs/"
	p.tenants.tenant.Status = tenancy.StatusPurged
	if doc := p.expect("GET", job+strings.ToUpper(jobID), "", 200, "", ""); doc["id"] != jobID || doc["org_id"] != org {
		t.Fatalf("the job that was read: %v", doc)
	}
	p.refused(f, "GET", job+"7", "", 400, "invalid_field", "job_id")
	p.refused(f, "GET", "/tenants/7/jobs/"+jobID, "", 400, "invalid_field", "org_id")
	f.err = ErrJobNotFound
	p.expect("GET", job+jobID, "", 404, "job_not_found", "")
	f.err = nil
	for _, path := range []string{export, archive} {
		p.refused(f, "POST", path, "", 404, "tenant_not_found", "")
	}
	p.tenants.err = tenancy.ErrNotFound
	p.refused(f, "GET", job+jobID, "", 404, "tenant_not_found", "")
}

func TestPurge(t *testing.T) {
	p, f := newService(t)
	path := "/tenants/" + org
	f.job = DataJob{ID: jobID, Kind: JobPurge, Status: JobQueued, CreatedAt: time.Now()}
	p.refused(f, "DELETE", path, "", 400, "invalid_field", "mode")
	p.refused(f, "DELETE", path+"?mode=archive", "", 400, "invalid_field", "mode")
	p.refused(f, "DELETE", "/tenants/7?mode=purge", "", 400, "invalid_field", "org_id")
	for _, status := range []tenancy.Status{tenancy.StatusActive, tenancy.StatusSuspended} {
		p.tenants.tenant.Status = status
		p.refused(f, "DELETE", path+"?mode=purge", "", 409, "tenant_not_cancelled", "")
	}

	// What the provider refuses changes nothing.
	p.tenants.tenant.Status = tenancy.StatusCancelled
	f.err = &Refusal{Status: 409, Code: "archive_required", Message: "archive the tenant first"}
	if doc := p.expect("DELETE", path+"?mode=purge", "", 409, "archive_required", ""); doc["message"] != "archive the tenant first" || p.tenants.tenant.Status != tenancy.StatusCancelled {
		t.Fatalf("a purge that was refused: %v, the tenant is %s", doc, p.tenants.tenant.Status)
	}
	// An error of the provider is its own, also one that would mean something else
	// from the store: the tenant is there, and is cancelled.
	for _, err := range []error{errors.New("the queue is down"), fmt.Errorf("the parent: %w", tenancy.ErrNotFound), fmt.Errorf("the archive: %w", tenancy.ErrNotCancelled)} {
		f.err = err
		if p.expect("DELETE", path+"?mode=purge", "", 500, "internal_error", ""); p.tenants.tenant.Status != tenancy.StatusCancelled {
			t.Fatalf("after a purge that failed with %q the tenant is %s", err, p.tenants.tenant.Status)
		}
	}
	f.err = nil

	// A job that the provider took is 202, and the tenant is being purged; so is the
	// same request again. The job that succeeded is 200, and the tenant is purged.
	for _, want := range []tenancy.Status{tenancy.StatusPurging, tenancy.StatusPurging} {
		doc := p.expect("DELETE", path+"?mode=purge", "", 202, "", "")
		if doc["id"] != jobID || doc["kind"] != "purge" || doc["org_id"] != org || doc["requested_by"] != "svc:console" || p.tenants.tenant.Status != want {
			t.Fatalf("the purge: %v, the tenant is %s", doc, p.tenants.tenant.Status)
		}
	}
	if !strings.Contains(p.log.String(), "asked for the purge") || !strings.Contains(p.log.String(), "by=svc:console") {
		t.Errorf("the log does not say who asked for the purge: %s", p.log)
	}
	f.job.Status, f.job.CompletedAt, f.job.Counts = JobSucceeded, time.Now(), map[string]int64{"invoices": 12}
	for range 2 {
		if doc := p.expect("DELETE", path+"?mode=purge", "", 200, "", ""); p.tenants.tenant.Status != tenancy.StatusPurged || fmt.Sprint(doc["counts"]) != "map[invoices:12]" {
			t.Fatalf("the purge that is done: %v, the tenant is %s", doc, p.tenants.tenant.Status)
		}
	}
	p.tenants.err = tenancy.ErrNotFound
	p.refused(f, "DELETE", path+"?mode=purge", "", 404, "tenant_not_found", "")
}

func TestEvents(t *testing.T) {
	p, f := newService(t)
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.FixedZone("", 3600))
	f.published = []events.Published{
		{Seq: 6, Event: events.Event{ID: "e6", Type: "invoice.paid", OrgID: org, Subject: "urn:billing:" + org + ":invoice/7", Actor: "user:1", Time: at, Data: json.RawMessage(`{"total": 5,  "note": "<b>"}`)}},
		{Seq: 9, Event: events.Event{ID: "e9", Type: "seat.added", OrgID: org, Time: at, Data: json.RawMessage(`{}`)}},
	}
	res, raw := p.send(p.token, "GET", "/events?after=5&type=billing.invoice.paid&type=seat.added", "")
	p.spec.check(t, "GET", "/events", res.StatusCode, raw)
	var page struct {
		Events     []json.RawMessage `json:"events"`
		NextCursor string            `json:"next_cursor"`
	}
	if err := json.Unmarshal(raw, &page); err != nil || len(page.Events) != 2 || page.NextCursor != "9" {
		t.Fatalf("the page: %s (%v)", raw, err)
	}
	// An event is the JSON that the relay publishes, byte for byte.
	for i, e := range f.published {
		if want, _ := json.Marshal(events.Envelope("billing", e.Event)); string(page.Events[i]) != string(want) {
			t.Errorf("event %d is %s, and was published as %s", i, page.Events[i], want)
		}
	}
	// "billing.invoice.paid" is the full name of "invoice.paid", and can be the short
	// name of a type whose first word is the product: both are asked for.
	want := events.Replay{After: 5, Limit: 100, OrgIDs: []string{org, parent}, Types: []string{"invoice.paid", "billing.invoice.paid", "seat.added"}}
	if f.replay.After != want.After || f.replay.Limit != want.Limit || !slices.Equal(f.replay.OrgIDs, want.OrgIDs) || !slices.Equal(f.replay.Types, want.Types) {
		t.Errorf("the replay was asked as %+v, want %+v", f.replay, want)
	}

	// A page without events keeps the cursor.
	f.published = nil
	if doc := p.expect("GET", "/events?after=9&limit=1000", "", 200, "", ""); doc["next_cursor"] != "9" || fmt.Sprint(doc["events"]) != "[]" || f.replay.Limit != 1000 || f.replay.Types != nil {
		t.Fatalf("an empty page: %v, asked as %+v", doc, f.replay)
	}
	if doc := p.expect("GET", "/events", "", 200, "", ""); doc["next_cursor"] != "0" || f.replay.After != 0 {
		t.Fatalf("the first page: %v, asked as %+v", doc, f.replay)
	}
	// The log may go on from further than its page: it has skipped what was not asked
	// for. The cursor is never before that of the request, or before an event of the page.
	f.next = 40
	if doc := p.expect("GET", "/events?after=9", "", 200, "", ""); doc["next_cursor"] != "40" {
		t.Errorf("a page without events, and a log that is at 40: %v", doc)
	}
	if doc := p.expect("GET", "/events?after=50", "", 200, "", ""); doc["next_cursor"] != "50" {
		t.Errorf("a log that is behind the cursor of the request: %v", doc)
	}
	f.published = []events.Published{{Seq: 60, Event: events.Event{ID: "e60", Type: "seat.added", OrgID: org, Time: at, Data: json.RawMessage(`{}`)}}}
	if doc := p.expect("GET", "/events?after=50", "", 200, "", ""); doc["next_cursor"] != "60" {
		t.Errorf("a log that is behind its own page: %v", doc)
	}
	f.next, f.published = 0, nil
	for _, tc := range [][2]string{
		{"?after=-1", "after"}, {"?after=x", "after"}, {"?after=1.5", "after"}, {"?after=", "after"}, {"?after=9223372036854775808", "after"},
		{"?limit=0", "limit"}, {"?limit=1001", "limit"},
		{"?type=Invoice.Paid", "type"}, {"?type=", "type"}, {"?type=invoice.paid&type=a%00b", "type"}, {"?type=billing.", "type"},
	} {
		p.refused(f, "GET", "/events"+tc[0], "", 400, "invalid_field", tc[1])
	}

	// A token without an org reaches no events: the log is not asked for all of them.
	p.token = p.platform.ServiceToken(t, audience, "console", "billing.tenant.manage")
	f.published = []events.Published{{Seq: 6, Event: events.Event{ID: "e6", Type: "invoice.paid", OrgID: org, Time: at, Data: json.RawMessage(`{}`)}}}
	before := f.calls
	if doc := p.expect("GET", "/events?after=3", "", 200, "", ""); doc["next_cursor"] != "3" || fmt.Sprint(doc["events"]) != "[]" || f.calls != before {
		t.Fatalf("a token without an org: %v, %d calls", doc, f.calls-before)
	}
	// A token of one org, without the scope subtree, reaches that org alone.
	p.token = p.platform.Token(t, auth.SignRequest{Subject: "svc:console", Audience: audience, OrgID: parent, Perms: []string{"billing.tenant.manage"}})
	if p.expect("GET", "/events", "", 200, "", ""); !slices.Equal(f.replay.OrgIDs, []string{parent}) {
		t.Fatalf("the orgs of a token without the scope subtree: %v", f.replay.OrgIDs)
	}
}

func TestTransfer(t *testing.T) {
	p, f := newService(t)
	active := tenancy.Tenant{Status: tenancy.StatusActive, UpdatedAt: time.Now()}
	suspended, purging := active, active
	suspended.Status, purging.Status = tenancy.StatusSuspended, tenancy.StatusPurging
	const idle, gone = "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	p.tenants.byID = map[string]tenancy.Tenant{org: active, other: active, idle: suspended, gone: purging}
	urn := "urn:billing:" + org + ":invoice/7"
	path := "/resources/urn:billing:" + org + ":invoice%2F7:transfer"
	to := `{"to_org_id": "` + other + `"}`

	f.result = TransferResult{More: map[string]any{"moved_lines": 3, "urn": "x", "to_org_id": "y"}}
	doc := p.expect("POST", path, `{"to_org_id": "`+strings.ToUpper(other)+`", "force": true, "reason": "merge", "keep_number": true}`, 200, "", "")
	if doc["urn"] != urn || doc["new_urn"] != "urn:billing:"+other+":invoice/7" || doc["from_org_id"] != org || doc["to_org_id"] != other || doc["moved_lines"] != float64(3) {
		t.Fatalf("the transfer: %v", doc)
	}
	got := f.transfer
	if got.URN != urn || got.Type != "invoice" || got.ID != "7" || got.FromOrgID != org || got.ToOrgID != other || !got.Force || got.Reason != "merge" ||
		got.RequestedBy != "svc:console" || !strings.Contains(string(got.Body), "keep_number") {
		t.Fatalf("the provider was asked %+v", got)
	}
	if !strings.Contains(p.log.String(), "control plane: transferred") {
		t.Errorf("the log does not have the transfer: %s", p.log)
	}
	// The provider and the answer have the URN with the id of the org as it is stored.
	if doc := p.expect("POST", "/resources/urn:billing:"+strings.ToUpper(org)+":invoice%2F7:transfer", to, 200, "", ""); doc["urn"] != urn || f.transfer.URN != urn || f.transfer.FromOrgID != org {
		t.Fatalf("a URN in upper case: %v, asked as %+v", doc, f.transfer)
	}
	// The slash of the URN as it is, its colons encoded, and a resource with a new id.
	f.result = TransferResult{NewID: "9"}
	for _, path := range []string{"/resources/" + urn + ":transfer", "/resources/urn%3Abilling%3A" + org + "%3Ainvoice%2F7:transfer"} {
		if doc := p.expect("POST", path, to, 200, "", ""); doc["new_urn"] != "urn:billing:"+other+":invoice/9" || f.transfer.ID != "7" {
			t.Fatalf("%s: %v, asked as %+v", path, doc, f.transfer)
		}
	}

	for _, tc := range []struct {
		path, body  string
		status      int
		code, field string
	}{
		{"/resources/urn:other:" + org + ":invoice%2F7:transfer", to, 400, "invalid_field", "urn"},
		{"/resources/urn:billing:acme:invoice%2F7:transfer", to, 400, "invalid_field", "urn"},
		{"/resources/urn:billing:" + org + ":invoice:transfer", to, 400, "invalid_field", "urn"},
		{"/resources/invoice%2F7:transfer", to, 400, "invalid_field", "urn"},
		{"/resources/" + urn + ":move", to, 404, "not_found", ""},
		{"/resources/" + urn, to, 404, "not_found", ""},
		{path, ``, 400, "invalid_field", "to_org_id"},
		{path, `{}`, 400, "invalid_field", "to_org_id"},
		{path, `{"to_org_id": "acme"}`, 400, "invalid_field", "to_org_id"},
		{path, `{"to_org_id": 5}`, 400, "invalid_field", "to_org_id"},
		{path, `{"to_org_id": "` + other + `", "reason": "` + strings.Repeat("x", 256) + `"}`, 400, "invalid_field", "reason"},
		{path, `{"to_org_id": "` + other + `"`, 400, "invalid_field", "body"},
		{path, to + `}`, 400, "invalid_field", "body"},
		{path, `{"to_org_id": "` + org + `"}`, 422, "invalid_field", "to_org_id"},
		{"/resources/urn:billing:" + org + ":seat%2F7:transfer", to, 422, "unsupported_resource_type", "urn"},
		{path, `{"to_org_id": "` + idle + `"}`, 409, "target_not_active", "to_org_id"},
		{path, `{"to_org_id": "` + gone + `"}`, 409, "target_not_active", "to_org_id"},
		{path, `{"to_org_id": "` + parent + `"}`, 409, "target_not_active", "to_org_id"},
		{"/resources/urn:billing:" + gone + ":invoice%2F7:transfer", to, 404, "resource_not_found", ""},
		{"/resources/urn:billing:" + parent + ":invoice%2F7:transfer", to, 404, "resource_not_found", ""},
	} {
		p.refused(f, "POST", tc.path, tc.body, tc.status, tc.code, tc.field)
	}
	// A resource of a suspended tenant can go to an active one.
	p.expect("POST", "/resources/urn:billing:"+idle+":invoice%2F7:transfer", to, 200, "", "")

	for _, tc := range []struct {
		err         error
		status      int
		code, field string
	}{
		{ErrResourceNotFound, 404, "resource_not_found", ""},
		{fmt.Errorf("transfer: %w", ErrUnsupportedType), 422, "unsupported_resource_type", "urn"},
		{&tenancy.LimitExceededError{Key: "invoices", Limit: 10, Current: 10, Requested: 1}, 409, "entitlement_exceeded", ""},
		{fmt.Errorf("target: %w", tenancy.ErrTenantSuspended), 409, "target_not_active", "to_org_id"},
		{&Refusal{Status: 409, Code: "invoice_open", Message: "close the invoice first"}, 409, "invoice_open", ""},
		{errors.New("deadlock detected"), 500, "internal_error", ""},
	} {
		f.err = tc.err
		p.expect("POST", path, to, tc.status, tc.code, tc.field)
	}
}
