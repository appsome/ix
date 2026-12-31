package outbox

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/appsome/ix/runtime/events"
	"github.com/appsome/ix/runtime/natsx/natstest"
)

var ctx = context.Background()

// open makes the tables of the block as schema.sql has them. It needs a database:
// IX_TEST_DSN.
func open(t *testing.T) (*Store, *sql.DB) {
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
	ddl := "DROP TABLE IF EXISTS outbox_events, outbox_relay, inbox_events;"
	for _, statement := range strings.Split(strings.Join(code, "\n"), ";") {
		if strings.Contains(statement, "outbox_") || strings.Contains(statement, "inbox_") {
			ddl += statement + ";"
		}
	}
	if _, err := database.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	return New(database), database
}

// record appends one event in a transaction of its own.
func record(t *testing.T, s *Store, org string) events.Event {
	t.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	// The keys are not in the order of the alphabet: the table must not sort them.
	e, err := s.AppendNew(events.WithActor(ctx, "user:1"), tx, "thing.made", org, struct {
		Name string `json:"name"`
		ID   int    `json:"id"`
	}{"a", 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return e
}

func count(t *testing.T, s *Store, query string, args ...any) (n int) {
	t.Helper()
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func sent(e events.Event) error { return nil }

func TestAppendFollowsTheTransaction(t *testing.T) {
	s, database := open(t)
	e := record(t, s, "org1")

	tx, _ := database.Begin()
	if _, err := s.AppendNew(ctx, tx, "thing.made", "org1", map[string]int{"n": 1}); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()
	if n := count(t, s, "SELECT count(*) FROM outbox_events"); n != 1 {
		t.Errorf("%d events after a commit and a rollback", n)
	}

	tx, _ = database.Begin()
	defer tx.Rollback()
	if _, err := s.AppendNew(ctx, tx, "thing.made", "no org", map[string]int{"n": 1}); err == nil {
		t.Error("an org that is no subject token is accepted")
	}
	if err := s.Append(ctx, tx, e); err == nil {
		t.Error("the same event is accepted twice")
	}
	if err := s.Append(ctx, nil, e); err == nil {
		t.Error("an event without a transaction is accepted")
	}
}

func TestTwoRelaysPublishEachEventOnceAndInOrder(t *testing.T) {
	s, database := open(t)
	const writers, each = 8, 25
	var mu sync.Mutex
	var published []string
	publish := func(e events.Event) error {
		mu.Lock()
		defer mu.Unlock()
		published = append(published, e.ID)
		return nil
	}
	relaying, stop := context.WithCancel(ctx)
	var relays, writing sync.WaitGroup
	for range 2 {
		relays.Go(func() {
			for relaying.Err() == nil {
				if _, err := s.RelayBatch(relaying, 7, publish); err != nil && relaying.Err() == nil {
					t.Error(err)
				}
			}
		})
	}
	for range writers {
		writing.Go(func() {
			for range each {
				tx, err := database.Begin()
				if err == nil {
					_, err = s.AppendNew(ctx, tx, "thing.made", "org1", map[string]int{"n": 1})
				}
				if err == nil {
					err = tx.Commit()
				}
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	writing.Wait()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if n, _, err := s.Unpublished(ctx); err != nil || time.Now().After(deadline) {
			t.Fatalf("%d events wait (%v)", n, err)
		} else if n == 0 {
			break
		}
	}
	stop()
	relays.Wait()

	rows, err := database.Query("SELECT id, published_seq FROM outbox_events ORDER BY published_seq")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for ; rows.Next(); n++ {
		var id string
		var seq int
		if err := rows.Scan(&id, &seq); err != nil {
			t.Fatal(err)
		}
		if seq != n+1 || n >= len(published) || published[n] != id {
			t.Fatalf("the event number %d has published_seq %d, or was not published at that place", n+1, seq)
		}
	}
	if n != writers*each || len(published) != n {
		t.Errorf("%d events are marked and %d were published, of %d", n, len(published), writers*each)
	}
}

func TestRelayStopsAtTheEventThatFails(t *testing.T) {
	s, _ := open(t)
	for range 5 {
		record(t, s, "org1")
	}
	calls := 0
	n, err := s.RelayBatch(ctx, 10, func(events.Event) error {
		if calls++; calls == 3 {
			return errors.New("down")
		}
		return nil
	})
	if n != 2 || err == nil {
		t.Fatalf("published %d (%v), want 2 and the error", n, err)
	}
	if waiting, oldest, err := s.Unpublished(ctx); waiting != 3 || oldest <= 0 || err != nil {
		t.Errorf("%d wait, the oldest for %v (%v)", waiting, oldest, err)
	}
	if n, err := s.RelayBatch(ctx, 2, sent); n != 2 || err != nil {
		t.Fatalf("a batch of 2 published %d (%v)", n, err)
	}
	if n, err := s.RelayBatch(ctx, 10, sent); n != 1 || err != nil {
		t.Fatalf("the rest: %d (%v)", n, err)
	}
	if n := count(t, s, "SELECT count(*) FROM outbox_events WHERE published_seq = seq AND published_at IS NOT NULL"); n != 5 {
		t.Errorf("%d of 5 events are numbered in the order they were written", n)
	}

	// The marks stay when the context ends while the batch is published.
	record(t, s, "org1")
	ending, end := context.WithCancel(ctx)
	if n, err := s.RelayBatch(ending, 10, func(events.Event) error { end(); return nil }); n != 1 || err != nil {
		t.Errorf("a batch whose context ends: %d (%v)", n, err)
	}
	if waiting, _, _ := s.Unpublished(ctx); waiting != 0 {
		t.Errorf("%d wait after it", waiting)
	}

	// A row that goes away while its batch is published takes no number with it.
	record(t, s, "org1")
	record(t, s, "org1")
	deleted := false
	if n, err := s.RelayBatch(ctx, 10, func(e events.Event) error {
		if !deleted {
			deleted = true
			_, err := s.db.Exec("DELETE FROM outbox_events WHERE id = $1", e.ID)
			return err
		}
		return nil
	}); n != 0 || err == nil {
		t.Errorf("a batch that lost a row: %d (%v)", n, err)
	}
	if n, err := s.RelayBatch(ctx, 10, sent); n != 1 || err != nil {
		t.Errorf("the batch again: %d (%v)", n, err)
	}
	if n := count(t, s, "SELECT max(published_seq) - count(*) FROM outbox_events"); n != 0 {
		t.Errorf("the numbers have %d gaps", n)
	}
}

func TestListPublishedAndPurge(t *testing.T) {
	s, _ := open(t)
	first := record(t, s, "a")
	record(t, s, "b")
	record(t, s, "a")
	record(t, s, "a") // stays unpublished
	if n, err := s.RelayBatch(ctx, 3, sent); n != 3 || err != nil {
		t.Fatal(n, err)
	}
	list := func(orgs []string, after int64, limit int, types ...string) []events.Published {
		t.Helper()
		got, _, err := s.ListPublished(ctx, events.Replay{After: after, Limit: limit, OrgIDs: orgs, Types: types})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	all := list(nil, 0, 10)
	if len(all) != 3 || all[0].Seq != 1 || all[2].Seq != 3 {
		t.Fatalf("all: %+v", all)
	}
	if got := all[0].Event; got.ID != first.ID || got.Type != "thing.made" || got.OrgID != "a" || got.Actor != "user:1" ||
		string(got.Data) != `{"name":"a","id":1}` || !got.Time.Equal(first.Time) {
		t.Errorf("the event came back as %+v, of %+v", got, first)
	}
	if got := list([]string{"a"}, 1, 10); len(got) != 1 || got[0].Seq != 3 {
		t.Errorf("org a after 1: %+v", got)
	}
	if got := list([]string{"a", "b"}, 0, 2); len(got) != 2 || got[1].OrgID != "b" {
		t.Errorf("two orgs, limit 2: %+v", got)
	}
	if got := list([]string{"c"}, 0, 10); len(got) != 0 {
		t.Errorf("org c: %+v", got)
	}
	if got := list(nil, 0, 10, "thing.lost", "thing.made"); len(got) != 3 {
		t.Errorf("two types, of which one has events: %+v", got)
	}
	if got := list([]string{"a"}, 0, 10, "thing.lost"); len(got) != 0 {
		t.Errorf("a type without events: %+v", got)
	}

	// The number to go on from. It is that of the last event of a page that is full, and
	// of the event published last when the page is not: who waits for an org without
	// events does not read the table from the same number at every call.
	for _, c := range []struct {
		orgs  []string
		after int64
		limit int
		want  int64
	}{
		{nil, 0, 10, 3}, {nil, 0, 3, 3}, {[]string{"a", "b"}, 0, 2, 2}, {[]string{"b"}, 0, 10, 3},
		{[]string{"c"}, 0, 10, 3}, {[]string{"c"}, 7, 10, 7},
	} {
		if _, next, err := s.ListPublished(ctx, events.Replay{After: c.after, Limit: c.limit, OrgIDs: c.orgs}); next != c.want || err != nil {
			t.Errorf("orgs %v after %d, limit %d: go on from %d (%v), want %d", c.orgs, c.after, c.limit, next, err, c.want)
		}
	}

	if _, err := s.db.Exec("UPDATE outbox_events SET published_at = now() - interval '2 hours' WHERE published_seq <= 2"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Purge(ctx, time.Hour, 1); n != 1 || err != nil {
		t.Errorf("a purge of one: %d (%v)", n, err)
	}
	if n, err := s.Purge(ctx, time.Hour, 10); n != 1 || err != nil {
		t.Errorf("the purge of the rest: %d (%v)", n, err)
	}
	if n := count(t, s, "SELECT count(*) FROM outbox_events"); n != 2 {
		t.Errorf("%d events are left, want the new one and the unpublished one", n)
	}
}

func TestInboxRunsTheHandlerOnce(t *testing.T) {
	s, _ := open(t)
	if TxFrom(ctx) != nil {
		t.Error("a transaction outside a handler")
	}
	runs := 0
	handle := func(context.Context) error { runs++; return nil }
	for i, want := range []bool{true, false} {
		if ran, err := s.Do(ctx, "c1", "e1", handle); ran != want || err != nil {
			t.Errorf("delivery %d: ran %v (%v)", i+1, ran, err)
		}
	}
	if ran, err := s.Do(ctx, "c2", "e1", handle); !ran || err != nil || runs != 2 {
		t.Errorf("another consumer: ran %v (%v), %d runs", ran, err, runs)
	}

	// What a handler that fails wrote is gone, and the event comes again.
	fail := errors.New("no")
	writeThen := func(result error) func(context.Context) error {
		return func(ctx context.Context) error {
			if _, err := s.AppendNew(ctx, TxFrom(ctx), "thing.seen", "org1", map[string]int{"n": 1}); err != nil {
				t.Error(err)
			}
			return result
		}
	}
	if _, err := s.Do(ctx, "c1", "e2", writeThen(fail)); !errors.Is(err, fail) {
		t.Errorf("a handler that fails: %v", err)
	}
	if n := count(t, s, "SELECT count(*) FROM outbox_events"); n != 0 {
		t.Errorf("%d events of a handler that failed", n)
	}
	if ran, err := s.Do(ctx, "c1", "e2", writeThen(nil)); !ran || err != nil {
		t.Errorf("the event again: ran %v (%v)", ran, err)
	}
	if n := count(t, s, "SELECT count(*) FROM outbox_events"); n != 1 {
		t.Errorf("%d events of a handler that ran once", n)
	}

	// Two deliveries at the same time.
	var together atomic.Int32
	var deliveries sync.WaitGroup
	for range 8 {
		deliveries.Go(func() {
			if _, err := s.Do(ctx, "c1", "e3", func(context.Context) error {
				together.Add(1)
				time.Sleep(20 * time.Millisecond)
				return nil
			}); err != nil {
				t.Error(err)
			}
		})
	}
	deliveries.Wait()
	if n := together.Load(); n != 1 {
		t.Errorf("the handler ran %d times for one event", n)
	}

	if _, err := s.db.Exec("UPDATE inbox_events SET handled_at = now() - interval '2 hours' WHERE event_id = 'e1'"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PurgeInbox(ctx, time.Hour, 10); n != 2 || err != nil {
		t.Errorf("the purge: %d (%v)", n, err)
	}
	if ran, _ := s.Do(ctx, "c1", "e3", handle); ran {
		t.Error("the purge took a new note")
	}
}

func TestStartChecksTheEnvironment(t *testing.T) {
	t.Setenv("NATS_URL", "")
	quiet, err := Start(ctx, nil)
	if err != nil || quiet.Store == nil {
		t.Fatalf("without NATS: %v", err)
	}
	if err := quiet.Subscribe("S", "d", nil, nil); err == nil {
		t.Error("a subscription without NATS")
	}
	quiet.Close()

	t.Setenv("NATS_URL", "nats://127.0.0.1:1")
	for _, env := range [][2]string{{"EVENTS_PRODUCT", "My App"}, {"EVENTS_MAX_AGE", "a week"}, {"EVENTS_MAX_AGE", "0"}, {"OUTBOX_RETENTION", "-1h"}} {
		t.Setenv("EVENTS_PRODUCT", "widgets")
		t.Setenv(env[0], env[1])
		if _, err := Start(ctx, nil); err == nil || !strings.Contains(err.Error(), env[0]) {
			t.Errorf("%s=%s: %v", env[0], env[1], err)
		}
		t.Setenv(env[0], "")
	}
}

func TestStartRelaysAndSubscribes(t *testing.T) {
	s, database := open(t)
	t.Setenv("NATS_URL", natstest.RunServer(t).ClientURL())
	t.Setenv("EVENTS_PRODUCT", "widgets")
	running, err := Start(ctx, database)
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close()

	got := make(chan events.CloudEvent, 1)
	handle := func(ctx context.Context, e events.CloudEvent, _ events.Delivery) error {
		if TxFrom(ctx) == nil || events.ActorFrom(ctx) != "user:1" {
			t.Error("the handler has no transaction, or not the actor of the event")
		}
		got <- e
		time.Sleep(100 * time.Millisecond) // Close waits for this
		return nil
	}
	if err := running.Subscribe("NONE", "things", nil, handle); err == nil {
		t.Error("a stream that does not exist")
	}
	if err := running.Subscribe("WIDGETS_EVENTS", "things", []string{"widgets.thing.>"}, handle); err != nil {
		t.Fatal(err)
	}
	e := record(t, s, "org1")
	select {
	case seen := <-got:
		if seen.ID != e.ID || seen.Type != "widgets.thing.made" || seen.OrgID != "org1" || seen.Source != "urn:widgets" {
			t.Errorf("got %+v, of %+v", seen, e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the event did not arrive")
	}
	running.Close() // waits for the handler, and its note
	if n := count(t, s, "SELECT count(*) FROM inbox_events WHERE consumer = 'things' AND event_id = $1", e.ID); n != 1 {
		t.Errorf("%d notes of the event", n)
	}
	running.Close() // twice is fine
}
