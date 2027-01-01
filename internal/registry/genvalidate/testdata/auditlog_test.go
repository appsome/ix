package auditlog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/appsome/ix/runtime/audit"
	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/authz"
)

var ctx = context.Background()

const (
	orgA = "0193b2c4-1f2e-7c3d-8a4b-00000000000a"
	orgB = "0193b2c4-1f2e-7c3d-8a4b-00000000000b"
)

// open makes the table of the block as schema.sql has it. It needs a database:
// IX_TEST_DSN.
func open(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("IX_TEST_DSN")
	if dsn == "" {
		t.Skip("IX_TEST_DSN is not set")
	}
	database, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	schema, err := os.ReadFile("../datastore/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	var code []string
	for _, line := range strings.Split(string(schema), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			code = append(code, line)
		}
	}
	ddl := "DROP TABLE IF EXISTS audit_events CASCADE;"
	for _, statement := range strings.Split(strings.Join(code, "\n"), ";") {
		if strings.Contains(statement, "audit_events") {
			ddl += statement + ";"
		}
	}
	if _, err := database.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	return New(database)
}

func count(t *testing.T, s *Store, table string) (n int) {
	t.Helper()
	if err := s.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// all lists every entry, the newest first.
func all(t *testing.T, s *Store, f Filter) []audit.Entry {
	t.Helper()
	f.Limit = MaxLimit
	entries, next, err := s.List(ctx, f)
	if err != nil || !next.IsZero() {
		t.Fatalf("list %+v: %v, and a next page at %+v", f, err, next)
	}
	return entries
}

func user(org string) context.Context {
	who := auth.WithPrincipal(ctx, &auth.Principal{Subject: "user:ada", OrgID: org})
	return audit.WithRequest(who, audit.RequestInfo{IP: "2001:DB8::1", UserAgent: "tests", RequestID: "req-1", TraceID: "abc"})
}

func TestRecordFollowsTheTransaction(t *testing.T) {
	s := open(t)
	at := time.Date(2030, 1, 15, 12, 0, 0, 123456000, time.UTC)
	entry := audit.Entry{
		At: at, Action: "invoice.void", EntityType: "invoice", EntityID: "17",
		Changes: audit.Diff(map[string]any{"state": "open", "note": nil}, map[string]any{"state": "void", "note": nil}),
	}

	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Record(user(orgA), tx, entry); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil || count(t, s, "audit_events") != 0 {
		t.Fatalf("after a rollback there are %d entries (%v)", count(t, s, "audit_events"), err)
	}

	tx, _ = s.db.Begin()
	if err := s.Record(user(orgA), tx, entry); err != nil {
		t.Fatal(err)
	}
	if count(t, s, "audit_events") != 0 {
		t.Fatal("the entry is there before the commit")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	got := all(t, s, Filter{OrgIDs: []string{orgA}})
	if len(got) != 1 {
		t.Fatalf("%d entries", len(got))
	}
	want := audit.Entry{
		ID: got[0].ID, At: at, OrgID: orgA, Actor: "user:ada", Action: "invoice.void", EntityType: "invoice", EntityID: "17",
		Changes: map[string]any{"state": map[string]any{"from": "open", "to": "void"}},
		Request: audit.RequestInfo{IP: "2001:db8::1", UserAgent: "tests", RequestID: "req-1", TraceID: "abc"},
		Outcome: audit.OutcomeOK,
	}
	if !reflect.DeepEqual(got[0], want) {
		t.Fatalf("read back\n%+v, want\n%+v", got[0], want)
	}

	if err := s.Record(user(orgA), nil, entry); err == nil {
		t.Error("Record without a transaction")
	}
}

func TestRecordStandalone(t *testing.T) {
	s := open(t)
	// An address that is none does not lose the entry.
	who := audit.WithRequest(ctx, audit.RequestInfo{IP: "not an address"})
	if err := s.RecordStandalone(who, audit.Entry{Actor: "svc:billing", Action: "export.read", Outcome: audit.OutcomeDenied}); err != nil {
		t.Fatal(err)
	}
	// What belongs to no org is seen only by who lists every org.
	if got := all(t, s, Filter{OrgIDs: []string{orgA, orgB}}); len(got) != 0 {
		t.Fatalf("an entry of no org is listed for an org: %+v", got)
	}
	got := all(t, s, Filter{AllOrgs: true})
	if len(got) != 1 || got[0].OrgID != "" || got[0].Request.IP != "" || got[0].Outcome != audit.OutcomeDenied || got[0].Actor != "svc:billing" {
		t.Fatalf("%+v", got)
	}

	for name, tc := range map[string]struct {
		who   context.Context
		entry audit.Entry
		want  error
	}{
		"nobody":               {ctx, audit.Entry{Action: "invoice.void"}, audit.ErrNoActor},
		"no action":            {user(orgA), audit.Entry{}, audit.ErrInvalid},
		"an org that is no id": {ctx, audit.Entry{Actor: "svc:x", Action: "invoice.void", OrgID: "acme"}, audit.ErrInvalid},
	} {
		if err := s.RecordStandalone(tc.who, tc.entry); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := count(t, s, "audit_events"); n != 1 {
		t.Fatalf("%d entries after three that were refused", n)
	}

	// What the database would refuse is cleaned, and the entry is kept.
	odd := audit.Entry{
		Actor: "user:" + strings.Repeat("x", 3000), Action: "invoice.void", EntityType: "invoice", EntityID: "7\x00' OR 1=1",
		Changes: map[string]any{"note\x00": "a\x00b", "bytes": "\xff"},
	}
	if err := s.RecordStandalone(ctx, odd); err != nil {
		t.Fatal(err)
	}
	got = all(t, s, Filter{AllOrgs: true, Action: "invoice.void"})
	if len(got) != 1 || len(got[0].Actor) != 256 || got[0].EntityID != "7\uFFFD' OR 1=1" || got[0].Changes["note\uFFFD"] != "a\uFFFDb" || got[0].Changes["bytes"] != "\uFFFD" {
		t.Fatalf("%+v", got)
	}
	// Also in the transaction of a change, which goes on.
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Record(ctx, tx, odd); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil || count(t, s, "audit_events") != 3 {
		t.Fatalf("commit: %v, %d entries", err, count(t, s, "audit_events"))
	}

	// What happened is recorded also when the client has gone away.
	gone, cancel := context.WithCancel(user(orgA))
	cancel()
	if err := s.RecordStandalone(gone, audit.Entry{Action: "invoice.read", Outcome: audit.OutcomeDenied}); err != nil {
		t.Fatal(err)
	}
	if got := all(t, s, Filter{OrgIDs: []string{orgA}}); len(got) != 1 || got[0].Actor != "user:ada" || got[0].Request.RequestID != "req-1" {
		t.Fatalf("%+v", got)
	}
}

// The migration that `ix migrate new audit` writes has the table and not its default
// partition: Atlas leaves partitions out. The service makes it.
func TestAfterTheMigration(t *testing.T) {
	s := open(t)
	asMigrated := func() {
		t.Helper()
		if _, err := s.db.Exec(`DROP TABLE audit_events_default`); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordStandalone(ctx, audit.Entry{Actor: "svc:x", Action: "invoice.pay"}); err == nil {
			t.Fatal("an entry without a partition to go to")
		}
	}
	asMigrated()
	if err := EnsurePartitions(ctx, s.db, time.Date(2030, 1, 15, 0, 0, 0, 0, time.UTC), 0); err != nil {
		t.Fatal(err)
	}
	if got := partitions(t, s); !reflect.DeepEqual(got, []string{"audit_events_default", "audit_events_y2030m01"}) {
		t.Fatalf("partitions %v", got)
	}

	asMigrated()
	if _, err := Start(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	// At once: the first request may come before the partitions of the months are made.
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Record(ctx, tx, audit.Entry{At: time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC), Actor: "svc:x", Action: "invoice.pay"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil || count(t, s, "audit_events_default") != 1 {
		t.Fatalf("commit: %v, %d entries in the default partition", err, count(t, s, "audit_events_default"))
	}
	// A service that cannot make it does not start.
	if _, err := s.db.Exec(`DROP TABLE audit_events_default`); err != nil {
		t.Fatal(err)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Start(stopped, s.db); err == nil || !strings.Contains(err.Error(), "PARTITION OF audit_events DEFAULT") {
		t.Fatalf("Start without the default partition: %v", err)
	}
}

func TestList(t *testing.T) {
	s := open(t)
	day := func(d int) time.Time { return time.Date(2030, 1, d, 0, 0, 0, 0, time.UTC) }
	for i, e := range []audit.Entry{
		{At: day(1), OrgID: orgA, Actor: "user:ada", Action: "invoice.void", EntityType: "invoice", EntityID: "1"},
		{At: day(2), OrgID: orgA, Actor: "user:bob", Action: "invoice.pay", EntityType: "invoice", EntityID: "1"},
		{At: day(3), OrgID: orgA, Actor: "user:ada", Action: "invoice.pay", EntityType: "invoice", EntityID: "2"},
		{At: day(4), OrgID: orgB, Actor: "user:ada", Action: "invoice.pay", EntityType: "order", EntityID: "1"},
		{At: day(5), Actor: "svc:platform", Action: "invoice.pay", EntityType: "invoice", EntityID: "1"},
	} {
		if err := s.RecordStandalone(ctx, e); err != nil {
			t.Fatalf("entry %d: %v", i, err)
		}
	}
	for name, tc := range map[string]struct {
		filter Filter
		days   []int // of the entries, the newest first
	}{
		"no org":               {Filter{}, nil},
		"no org, a field":      {Filter{Actor: "user:ada"}, nil},
		"one org":              {Filter{OrgIDs: []string{orgA}}, []int{3, 2, 1}},
		"an org in upper case": {Filter{OrgIDs: []string{strings.ToUpper(orgB)}}, []int{4}},
		"two orgs":             {Filter{OrgIDs: []string{orgA, orgB}}, []int{4, 3, 2, 1}},
		"every org":            {Filter{AllOrgs: true}, []int{5, 4, 3, 2, 1}},
		"every org wins":       {Filter{AllOrgs: true, OrgIDs: []string{orgB}}, []int{5, 4, 3, 2, 1}},
		"an actor":             {Filter{AllOrgs: true, Actor: "user:ada"}, []int{4, 3, 1}},
		"an action":            {Filter{AllOrgs: true, Action: "invoice.void"}, []int{1}},
		"a type":               {Filter{AllOrgs: true, EntityType: "invoice"}, []int{5, 3, 2, 1}},
		"an id":                {Filter{AllOrgs: true, EntityID: "1"}, []int{5, 4, 2, 1}},
		"an entity":            {Filter{OrgIDs: []string{orgA}, EntityType: "invoice", EntityID: "1"}, []int{2, 1}},
		"from a day on":        {Filter{AllOrgs: true, From: day(3)}, []int{5, 4, 3}},
		"before a day":         {Filter{AllOrgs: true, To: day(3)}, []int{2, 1}},
		"between":              {Filter{AllOrgs: true, From: day(2), To: day(4)}, []int{3, 2}},
		"nothing fits":         {Filter{OrgIDs: []string{orgB}, Actor: "user:bob"}, nil},
		"an actor in two orgs": {Filter{OrgIDs: []string{orgA, orgB}, Actor: "user:ada"}, []int{4, 3, 1}},
		"an action in an org":  {Filter{OrgIDs: []string{orgA}, Action: "invoice.pay"}, []int{3, 2}},
		"a type in two orgs":   {Filter{OrgIDs: []string{orgA, orgB}, EntityType: "invoice"}, []int{3, 2, 1}},
		"an id in two orgs":    {Filter{OrgIDs: []string{orgA, orgB}, EntityID: "2"}, []int{3}},
		"between, in two orgs": {Filter{OrgIDs: []string{orgA, orgB}, From: day(2), To: day(4)}, []int{3, 2}},
	} {
		var days []int
		for _, e := range all(t, s, tc.filter) {
			days = append(days, e.At.Day())
		}
		if !reflect.DeepEqual(days, tc.days) {
			t.Errorf("%s: the entries of the days %v, want %v", name, days, tc.days)
		}
	}
	for name, f := range map[string]Filter{
		"an org that is no id":    {OrgIDs: []string{"acme"}},
		"a limit below nothing":   {AllOrgs: true, Limit: -1},
		"a cursor without a time": {AllOrgs: true, Before: Cursor{ID: orgA}},
		"a cursor without an id":  {AllOrgs: true, Before: Cursor{At: day(1)}},
	} {
		if got, _, err := s.List(ctx, f); err == nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestListInPages(t *testing.T) {
	s := open(t)
	// The same moment for all: the id decides the order.
	at := time.Date(2030, 1, 15, 0, 0, 0, 0, time.UTC)
	for i := range 205 {
		if err := s.RecordStandalone(ctx, audit.Entry{At: at, OrgID: orgA, Actor: "user:ada", Action: "invoice.pay", EntityID: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	var sizes []int
	f := Filter{OrgIDs: []string{orgA}}
	for last := ""; ; {
		page, next, err := s.List(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, len(page))
		for _, e := range page {
			if seen[e.ID] || last != "" && e.ID >= last {
				t.Fatalf("the entry %s comes twice or out of order after %s", e.ID, last)
			}
			seen[e.ID], last = true, e.ID
		}
		// An entry that is added between two pages is not in the next one.
		if err := s.RecordStandalone(ctx, audit.Entry{At: at.Add(time.Hour), OrgID: orgA, Actor: "user:ada", Action: "invoice.pay"}); err != nil {
			t.Fatal(err)
		}
		if next.IsZero() {
			break
		}
		f.Before = next
	}
	if !reflect.DeepEqual(sizes, []int{50, 50, 50, 50, 5}) || len(seen) != 205 {
		t.Fatalf("pages of %v with %d entries", sizes, len(seen))
	}
	// A page that ends with the last entry has no next one.
	if page, next, err := s.List(ctx, Filter{OrgIDs: []string{orgA}, Limit: 205}); err != nil || len(page) != MaxLimit || next.IsZero() {
		t.Fatalf("a limit above the most: %d entries, next %+v (%v)", len(page), next, err)
	}
	if page, next, err := s.List(ctx, Filter{OrgIDs: []string{orgA}, Limit: 5, Before: f.Before}); err != nil || len(page) != 5 || !next.IsZero() {
		t.Fatalf("the last page, as long as its limit: %d entries, next %+v (%v)", len(page), next, err)
	}

	// Pages of two orgs, and of every org: each has the newest entries of all, in one order.
	for i := range 30 {
		if err := s.RecordStandalone(ctx, audit.Entry{At: at, OrgID: orgB, Actor: "user:ada", Action: "invoice.pay", EntityID: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []Filter{{OrgIDs: []string{orgA, orgB}, Limit: 70}, {AllOrgs: true, Limit: 70}} {
		var sizes []int
		var prev audit.Entry
		orgs := map[string]int{}
		for {
			page, next, err := s.List(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			sizes = append(sizes, len(page))
			for _, e := range page {
				if prev.ID != "" && !(e.At.Before(prev.At) || e.At.Equal(prev.At) && e.ID < prev.ID) {
					t.Fatalf("%+v: the entry %s %s comes after %s %s", f, e.At, e.ID, prev.At, prev.ID)
				}
				prev = e
				orgs[e.OrgID]++
			}
			if next.IsZero() {
				break
			}
			f.Before = next
		}
		if !reflect.DeepEqual(sizes, []int{70, 70, 70, 30}) || orgs[orgA] != 210 || orgs[orgB] != 30 {
			t.Fatalf("%+v: pages of %v with %v entries of each org", f, sizes, orgs)
		}
	}
}

func partitions(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.db.Query(`SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = to_regclass('audit_events') ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	return names
}

func TestPartitions(t *testing.T) {
	s := open(t)
	record := func(at time.Time) {
		t.Helper()
		if err := s.RecordStandalone(ctx, audit.Entry{At: at, Actor: "svc:x", Action: "invoice.pay"}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2030, 11, 20, 9, 0, 0, 0, time.UTC)
	// Entries that came before their partition, and one of a month far away.
	inDecember := time.Date(2030, 12, 5, 0, 0, 0, 0, time.UTC)
	record(inDecember)
	record(inDecember.AddDate(2, 0, 0))
	if count(t, s, "audit_events_default") != 2 {
		t.Fatal("an entry without a partition is not in the default one")
	}

	// A session in another time zone makes the same months.
	tokyo, err := sql.Open("postgres", os.Getenv("IX_TEST_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer tokyo.Close()
	tokyo.SetMaxOpenConns(1)
	if _, err := tokyo.Exec(`SET TIME ZONE 'Asia/Tokyo'`); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePartitions(ctx, tokyo, now, 0); err != nil {
		t.Fatal(err)
	}
	// Several replicas start at once.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- EnsurePartitions(ctx, s.db, now, 2)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"audit_events_default", "audit_events_y2030m11", "audit_events_y2030m12", "audit_events_y2031m01"}
	if got := partitions(t, s); !reflect.DeepEqual(got, want) {
		t.Fatalf("partitions %v, want %v", got, want)
	}
	// The entry of December moved, and none is lost or doubled.
	if count(t, s, "audit_events_y2030m12") != 1 || count(t, s, "audit_events_default") != 1 || count(t, s, "audit_events") != 2 {
		t.Fatalf("december %d, default %d, all %d", count(t, s, "audit_events_y2030m12"), count(t, s, "audit_events_default"), count(t, s, "audit_events"))
	}
	// A month begins and ends at midnight UTC, whatever the time zone of the session
	// that made its partition.
	for at, want := range map[time.Time]string{
		time.Date(2030, 10, 31, 23, 59, 59, 999999000, time.UTC): "audit_events_default",
		time.Date(2030, 11, 1, 0, 0, 0, 0, time.UTC):             "audit_events_y2030m11",
		time.Date(2030, 11, 30, 23, 59, 59, 999999000, time.UTC): "audit_events_y2030m11",
		time.Date(2030, 12, 1, 0, 0, 0, 0, time.UTC):             "audit_events_y2030m12",
	} {
		record(at)
		var in string
		if err := s.db.QueryRow(`SELECT tableoid::regclass::text FROM audit_events WHERE at = $1`, at).Scan(&in); err != nil || in != want {
			t.Errorf("the entry of %s is in %s, want %s (%v)", at.Format(time.RFC3339Nano), in, want, err)
		}
	}
	// What is read is in UTC, also in such a session.
	if got, _, err := New(tokyo).List(ctx, Filter{AllOrgs: true, Limit: 1}); err != nil || len(got) != 1 || got[0].At.Location() != time.UTC {
		t.Fatalf("read in another time zone: %+v (%v)", got, err)
	}
	// Again changes nothing.
	if err := EnsurePartitions(ctx, s.db, now, 2); err != nil || !reflect.DeepEqual(partitions(t, s), want) || count(t, s, "audit_events") != 6 {
		t.Fatalf("a second run: %v, %v, %d entries", err, partitions(t, s), count(t, s, "audit_events"))
	}

	// Three months later: the old months go, as the setting says.
	later := now.AddDate(0, 3, 0) // February 2031
	if err := EnsurePartitions(ctx, s.db, later, 2); err != nil {
		t.Fatal(err)
	}
	if dropped, err := DropOldPartitions(ctx, s.db, later, 0); err != nil || dropped != nil || len(partitions(t, s)) != 7 {
		t.Fatalf("keep all: dropped %v (%v), left %v", dropped, err, partitions(t, s))
	}
	dropped, err := DropOldPartitions(ctx, s.db, later, 1)
	if err != nil || !reflect.DeepEqual(dropped, []string{"audit_events_y2030m11", "audit_events_y2030m12"}) {
		t.Fatalf("keep one month: dropped %v (%v)", dropped, err)
	}
	want = []string{"audit_events_default", "audit_events_y2031m01", "audit_events_y2031m02", "audit_events_y2031m03", "audit_events_y2031m04"}
	if got := partitions(t, s); !reflect.DeepEqual(got, want) || count(t, s, "audit_events") != 2 {
		t.Fatalf("partitions %v, want %v; %d entries are left", got, want, count(t, s, "audit_events"))
	}
	if dropped, err := DropOldPartitions(ctx, s.db, later, 1); err != nil || dropped != nil {
		t.Fatalf("a second run: dropped %v (%v)", dropped, err)
	}
}

// Partitions are made and dropped while entries are written and read, by two replicas
// at once, month after month: nothing fails, and nothing waits for ever.
func TestPartitionsWhileTheTableIsUsed(t *testing.T) {
	s := open(t)
	s.db.SetMaxOpenConns(16)
	start := time.Date(2030, 1, 15, 9, 0, 0, 0, time.UTC)
	if err := EnsurePartitions(ctx, s.db, start, 2); err != nil {
		t.Fatal(err)
	}
	var failed, done atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	use := func(do func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := do(); err != nil {
					failed.Add(1)
					t.Log(err)
				}
				done.Add(1)
			}
		}()
	}
	for range 3 {
		// This month, which has its partition, and one to come, whose entries move.
		use(func() error {
			return s.RecordStandalone(ctx, audit.Entry{At: start, OrgID: orgA, Actor: "svc:x", Action: "invoice.pay"})
		})
		use(func() error {
			return s.RecordStandalone(ctx, audit.Entry{At: start.AddDate(0, 6, 0), OrgID: orgA, Actor: "svc:x", Action: "invoice.pay"})
		})
		use(func() error { _, _, err := s.List(ctx, Filter{OrgIDs: []string{orgA}}); return err })
	}
	for m := 1; m <= 12; m++ {
		now := start.AddDate(0, m, 0)
		var replicas sync.WaitGroup
		for range 2 {
			replicas.Add(1)
			go func() {
				defer replicas.Done()
				if err := EnsurePartitions(ctx, s.db, now, 2); err != nil {
					failed.Add(1)
					t.Log(err)
				}
				if _, err := DropOldPartitions(ctx, s.db, now, 1); err != nil {
					failed.Add(1)
					t.Log(err)
				}
			}()
		}
		replicas.Wait()
	}
	close(stop)
	wg.Wait()
	if failed.Load() != 0 || done.Load() == 0 {
		t.Fatalf("%d of %d calls failed", failed.Load(), done.Load())
	}
	want := []string{"audit_events_default", "audit_events_y2030m12", "audit_events_y2031m01", "audit_events_y2031m02", "audit_events_y2031m03"}
	if got := partitions(t, s); !reflect.DeepEqual(got, want) {
		t.Fatalf("partitions %v, want %v", got, want)
	}
}

func TestAChangeOfThePoliciesIsRecorded(t *testing.T) {
	s := open(t)
	svc, err := authz.NewInMemoryServiceForTesting(authz.WithAuditor(AuthzAuditor{Store: s}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddPolicy(authz.WithActor(ctx, "user:42"), authz.PolicyRow{Subject: "editor", Domain: "*", Resource: "/invoices", Action: "GET"}); err != nil {
		t.Fatal(err)
	}
	got := all(t, s, Filter{AllOrgs: true})
	if len(got) != 1 || got[0].Actor != "user:42" || got[0].Action != authz.AuditActionPolicyAdded || got[0].EntityType != authz.EntityTypePolicy ||
		got[0].EntityID == "" || got[0].OrgID != "" || len(got[0].Changes) == 0 {
		t.Fatalf("after a policy was added: %+v", got)
	}

	// A role in an org is an entry of that org. Without an actor it is recorded all the same.
	if _, err := svc.AddGroupingPolicy(ctx, authz.GroupingRow{User: "user:7", Role: "editor", Domain: authz.Domain(orgA)}); err != nil {
		t.Fatal(err)
	}
	got = all(t, s, Filter{OrgIDs: []string{orgA}})
	if len(got) != 1 || got[0].Actor != "svc:unknown" || got[0].Action != authz.AuditActionGroupingAdded || got[0].OrgID != orgA {
		t.Fatalf("after a role was given: %+v", got)
	}
	// The principal of the request is the actor when nothing else says who it is.
	if _, err := svc.RemoveGroupingPolicy(user(orgB), authz.GroupingRow{User: "user:7", Role: "editor", Domain: authz.Domain(orgA)}); err != nil {
		t.Fatal(err)
	}
	if got = all(t, s, Filter{OrgIDs: []string{orgA}}); len(got) != 2 || got[0].Actor != "user:ada" || got[0].Request.RequestID != "req-1" {
		t.Fatalf("after a role was taken: %+v", got)
	}
	// A role given by support for a user, in a request whose client went away: the
	// role is given, so the entry is there, and says for whom.
	support, cancel := context.WithCancel(auth.WithPrincipal(ctx, &auth.Principal{Subject: "user:42", Actor: "user:support-1", OrgID: orgA}))
	cancel()
	if _, err := svc.AddGroupingPolicy(support, authz.GroupingRow{User: "user:8", Role: "editor", Domain: authz.Domain(orgA)}); err != nil {
		t.Fatal(err)
	}
	if got = all(t, s, Filter{OrgIDs: []string{orgA}}); len(got) != 3 || got[0].Actor != "user:support-1" || got[0].OnBehalfOf != "user:42" {
		t.Fatalf("after a role was given by support: %+v", got)
	}
}

func TestStartAndCapture(t *testing.T) {
	s := open(t)
	for _, bad := range []string{"many", "-1", "1.5"} {
		t.Setenv("AUDIT_RETENTION_MONTHS", bad)
		if _, err := Start(ctx, s.db); err == nil {
			t.Errorf("AUDIT_RETENTION_MONTHS=%s is accepted", bad)
		}
	}
	t.Setenv("AUDIT_RETENTION_MONTHS", "12")
	running, stop := context.WithCancel(ctx)
	store, err := Start(running, s.db)
	if err != nil {
		t.Fatal(err)
	}
	// The partitions of this month and of the next two come without a call.
	deadline := time.Now().Add(10 * time.Second)
	for len(partitions(t, s)) != 4 {
		if time.Now().After(deadline) {
			t.Fatalf("partitions %v", partitions(t, s))
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop()
	if err := store.RecordStandalone(ctx, audit.Entry{Actor: "svc:x", Action: "invoice.pay"}); err != nil || count(t, s, "audit_events_default") != 0 {
		t.Fatalf("an entry of now: %v, and %d in the default partition", err, count(t, s, "audit_events_default"))
	}

	// The middleware of the server: the address is that of the peer unless a proxy is trusted.
	seen := func() audit.RequestInfo {
		var info audit.RequestInfo
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "10.1.2.3:4000"
		r.Header.Set("X-Forwarded-For", "203.0.113.9")
		MustCapture()(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			info = audit.RequestFrom(r.Context())
		})).ServeHTTP(httptest.NewRecorder(), r)
		return info
	}
	if got := seen(); got.IP != "10.1.2.3" || got.RequestID == "" {
		t.Errorf("without a trusted proxy: %+v", got)
	}
	t.Setenv("AUDIT_TRUSTED_PROXIES", "10.0.0.0/8")
	if got := seen(); got.IP != "203.0.113.9" {
		t.Errorf("behind a trusted proxy: %+v", got)
	}
	t.Setenv("AUDIT_TRUSTED_PROXIES", "the load balancer")
	func() {
		defer func() {
			if recover() == nil {
				t.Error("a bad AUDIT_TRUSTED_PROXIES is accepted")
			}
		}()
		MustCapture()
	}()
}
