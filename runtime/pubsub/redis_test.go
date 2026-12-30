package pubsub

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func redisBroker(t *testing.T, server *miniredis.Miniredis, prefix string) *RedisBroker {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	b, err := NewRedisBroker(ctx, RedisOptions{URL: "redis://" + server.Addr(), Prefix: prefix, PingInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewRedisBroker: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// TestRedisBroker_AnUnreachableRedisFailsTheConstructor: a broken Redis is a
// startup failure, not a silent first lost event.
func TestRedisBroker_AnUnreachableRedisFailsTheConstructor(t *testing.T) {
	server := miniredis.RunT(t)
	addr := server.Addr()
	server.Close()

	_, err := NewRedisBroker(context.Background(), RedisOptions{URL: "redis://" + addr})

	if err == nil || !strings.Contains(err.Error(), "redis ping") {
		t.Fatalf("err = %v, want a redis ping failure", err)
	}
}

func TestRedisBroker_RefusesWhatItCannotUse(t *testing.T) {
	for name, opts := range map[string]RedisOptions{
		"no url":             {},
		"not a redis url":    {URL: "http://example"},
		"a glob in a prefix": {URL: "redis://127.0.0.1:1", Prefix: "app*"},
	} {
		if _, err := NewRedisBroker(context.Background(), opts); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// TestRedisBroker_TheURLsPasswordStaysOutOfItsErrors: the URL is a secret.
func TestRedisBroker_TheURLsPasswordStaysOutOfItsErrors(t *testing.T) {
	_, err := NewRedisBroker(context.Background(), RedisOptions{URL: "redis://:s3cret@127.0.0.1:1"})

	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("err = %v, want an error without the password", err)
	}
}

// TestInProcessBroker_AFullSubscriberIsCounted: a dropped payload was
// silent; pubsub_dropped_total shows a subscriber that falls behind.
func TestInProcessBroker_AFullSubscriberIsCounted(t *testing.T) {
	const topic = "dropped_topic"
	b := NewInProcessBroker()
	defer b.Close()
	subscribe(t, b, topic) // never read
	before := testutil.ToFloat64(dropped.WithLabelValues(topic))

	for i := 0; i < defaultSubscriberBuffer+3; i++ {
		if err := b.Publish(context.Background(), topic, []byte("x")); err != nil {
			t.Fatalf("Publish: %v", err)
		}
	}

	if got := testutil.ToFloat64(dropped.WithLabelValues(topic)) - before; got != 3 {
		t.Fatalf("dropped %v, want 3", got)
	}
}
