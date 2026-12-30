package pubsub

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"

	"github.com/appsome/ix/runtime/natsx"
	"github.com/appsome/ix/runtime/natsx/natstest"
)

func natsBroker(t *testing.T, s *server.Server, prefix string) *NATSBroker {
	t.Helper()
	b, err := NewNATSBroker(context.Background(), NATSOptions{Config: natsx.Config{URL: s.ClientURL()}, Prefix: prefix, PingInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewNATSBroker: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func waitForNoClients(t *testing.T, s *server.Server) {
	t.Helper()
	waitFor(t, "the connections to end", func() bool { return s.NumClients() == 0 })
}

func TestNATSBroker_RefusesWhatItCannotUse(t *testing.T) {
	s := natstest.RunServer(t)
	cfg := natsx.Config{URL: s.ClientURL()}
	for name, opts := range map[string]NATSOptions{
		"no server":               {Prefix: "app"},
		"no prefix":               {Config: cfg},
		"a wildcard in a prefix":  {Config: cfg, Prefix: "app.*"},
		"a space in a prefix":     {Config: cfg, Prefix: "my app"},
		"an empty part of prefix": {Config: cfg, Prefix: "app."},
	} {
		if _, err := NewNATSBroker(context.Background(), opts); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	waitForNoClients(t, s)
}

// The server would cut the connection over a longer subject, without an error
// from Publish.
func TestNATSBroker_RefusesATopicWithoutASubject(t *testing.T) {
	b := natsBroker(t, natstest.RunServer(t), "app")
	ch := subscribe(t, b, topicA)

	for name, topic := range map[string]string{"empty": "", "too long": strings.Repeat("x", natsx.MaxSubject), "too long once escaped": strings.Repeat("/", natsx.MaxSubject/2)} {
		if err := b.Publish(context.Background(), topic, []byte("x")); err == nil {
			t.Errorf("%s: no error", name)
		}
	}

	publish(t, b, topicA, "still connected")
	expect(t, ch, "still connected")
}

func TestNATSBroker_PingFailsWhileTheServerIsAway(t *testing.T) {
	s := natstest.RunServer(t)
	b := natsBroker(t, s, "app")
	if err := b.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	s.Shutdown()
	waitFor(t, "the connection to drop", func() bool { return !b.conn.IsConnected() })

	if err := b.Ping(context.Background()); err == nil {
		t.Error("no error")
	}
}

// Without permission for its subjects a broker would hear nothing, in silence.
func TestNATSBroker_AUserWithoutPermissionFailsTheConstructor(t *testing.T) {
	allowed := &server.SubjectPermission{Allow: []string{"app.>"}}
	s := natstest.RunServer(t, func(o *server.Options) {
		o.Users = []*server.User{{Username: "app", Password: "app", Permissions: &server.Permissions{Publish: allowed, Subscribe: allowed}}}
	})
	cfg := natsx.Config{URL: "nats://app:app@" + s.Addr().String()}

	if _, err := NewNATSBroker(context.Background(), NATSOptions{Config: cfg, Prefix: "other"}); err == nil {
		t.Error("another prefix: no error")
	}
	waitForNoClients(t, s)
	b, err := NewNATSBroker(context.Background(), NATSOptions{Config: cfg, Prefix: "app"})
	if err != nil {
		t.Fatalf("its own prefix: %v", err)
	}
	_ = b.Close()
}

func TestNATSBroker_EndsWithItsContext(t *testing.T) {
	s := natstest.RunServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	b, err := NewNATSBroker(ctx, NATSOptions{Config: natsx.Config{URL: s.ClientURL()}, Prefix: "app"})
	if err != nil {
		t.Fatalf("NewNATSBroker: %v", err)
	}
	ch := subscribe(t, b, topicA)

	cancel()

	expectClosed(t, ch)
	waitForNoClients(t, s)
}
