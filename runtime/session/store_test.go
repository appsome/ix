package session

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

// stores runs a test on the memory store, and on PostgreSQL when IX_TEST_DSN names a
// database for tests. There it drops the table auth_sessions.
func stores(t *testing.T, test func(*testing.T, Store)) {
	t.Run("memory", func(t *testing.T) { test(t, NewMemoryStore()) })
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("IX_TEST_DSN")
		if dsn == "" {
			t.Skip("IX_TEST_DSN is not set")
		}
		db, err := sql.Open("postgres", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec("DROP TABLE IF EXISTS auth_sessions;" + Schema); err != nil {
			t.Fatal(err)
		}
		test(t, NewPostgresStore(db))
	})
}

func TestStore(t *testing.T) {
	stores(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		at := time.Date(2026, 1, 2, 3, 4, 5, 6000, time.UTC)
		full := func() Session {
			return Session{
				Subject: "ada", Data: map[string]string{"org": "o1"}, CSRFToken: "c", AuthTime: at,
				ExpiresAt: at.Add(time.Hour), EndsAt: at.Add(2 * time.Hour),
				Secret: []byte{0, 1, 255}, CheckAt: at.Add(time.Minute), FailingSince: at.Add(time.Second),
			}
		}
		bare := Session{Subject: "bob", AuthTime: at, ExpiresAt: at, EndsAt: at, CheckAt: at}
		same := func(key string, want Session) {
			t.Helper()
			got, err := store.Get(ctx, []byte(key))
			if err != nil {
				t.Fatal(err)
			}
			for _, at := range []*time.Time{&got.AuthTime, &got.ExpiresAt, &got.EndsAt, &got.CheckAt, &got.FailingSince} {
				*at = at.UTC()
			}
			if !reflect.DeepEqual(*got, want) {
				t.Errorf("got  %+v\nwant %+v", *got, want)
			}
		}
		missing := func(key string) {
			t.Helper()
			if _, err := store.Get(ctx, []byte(key)); !errors.Is(err, ErrNotFound) {
				t.Errorf("Get(%q) = %v, want ErrNotFound", key, err)
			}
		}
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}

		given := full()
		must(store.Create(ctx, []byte("full"), &given))
		must(store.Create(ctx, []byte("bare"), &bare))
		same("full", full())
		same("bare", bare)
		missing("other")

		// What somebody does with a session they gave or got does not change the stored one.
		given.Data["org"], given.Secret[0] = "o2", 9
		same("full", full())
		got, _ := store.Get(ctx, []byte("full"))
		got.Data["org"], got.Secret[0] = "o2", 9
		same("full", full())

		must(store.Update(ctx, []byte("full"), func(s *Session) bool { s.Data["org"] = "o3"; return false }))
		same("full", full())
		changed := Session{
			Subject: "eve", Data: map[string]string{"org": "o4"}, CSRFToken: "d", AuthTime: at.Add(1000),
			ExpiresAt: at.Add(2000), EndsAt: at.Add(3000), Secret: []byte{7}, CheckAt: at.Add(4000),
		}
		must(store.Update(ctx, []byte("full"), func(s *Session) bool { *s = changed; return true }))
		same("full", changed)
		same("bare", bare)
		if err := store.Update(ctx, []byte("other"), func(*Session) bool { return true }); !errors.Is(err, ErrNotFound) {
			t.Errorf("Update of a missing session = %v, want ErrNotFound", err)
		}

		must(store.Create(ctx, []byte("bare2"), &bare))
		must(store.DeleteSubject(ctx, "bob"))
		missing("bare")
		missing("bare2")
		same("full", changed)

		must(store.DeleteExpired(ctx, changed.ExpiresAt.Add(-1000)))
		same("full", changed)
		must(store.DeleteExpired(ctx, changed.ExpiresAt))
		missing("full")

		must(store.Create(ctx, []byte("full"), &given))
		must(store.Delete(ctx, []byte("full")))
		must(store.Delete(ctx, []byte("full")))
		missing("full")
	})
}

func TestStore_UpdatesDoNotGetLost(t *testing.T) {
	stores(t, func(t *testing.T, store Store) {
		ctx, now := context.Background(), time.Now()
		if err := store.Create(ctx, []byte("k"), &Session{AuthTime: now, ExpiresAt: now, EndsAt: now, CheckAt: now}); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				if err := store.Update(ctx, []byte("k"), func(s *Session) bool { s.CSRFToken += "x"; return true }); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if s, err := store.Get(ctx, []byte("k")); err != nil || len(s.CSRFToken) != 20 {
			t.Errorf("%d updates were kept, want 20 (%v)", len(s.CSRFToken), err)
		}
	})
}
