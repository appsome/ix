package pubsub

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/appsome/ix/runtime/natsx"
	"github.com/appsome/ix/runtime/natsx/natstest"
)

// natsConn is natsx.Connect with a shorter pause between reconnects.
func natsConn(t *testing.T, s *server.Server) *nats.Conn {
	t.Helper()
	nc, err := nats.Connect(s.ClientURL(), nats.MaxReconnects(-1), nats.ReconnectWait(20*time.Millisecond), nats.DrainTimeout(time.Second))
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { natsx.Close(nc) })
	return nc
}

func natsBroker(t *testing.T, s *server.Server, prefix string) *NATSBroker {
	t.Helper()
	b, err := NewNATSBroker(context.Background(), NATSOptions{Conn: natsConn(t, s), Prefix: prefix, PingInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewNATSBroker: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func TestNATSBroker_RefusesWhatItCannotUse(t *testing.T) {
	nc := natsConn(t, natstest.RunServer(t))
	for name, opts := range map[string]NATSOptions{
		"no connection":           {Prefix: "app"},
		"no prefix":               {Conn: nc},
		"a wildcard in a prefix":  {Conn: nc, Prefix: "app.*"},
		"a space in a prefix":     {Conn: nc, Prefix: "my app"},
		"an empty part of prefix": {Conn: nc, Prefix: "app."},
	} {
		if _, err := NewNATSBroker(context.Background(), opts); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if n := nc.NumSubscriptions(); n != 0 {
		t.Errorf("%d subscriptions left", n)
	}
}

// The server would cut the connection over a longer subject, without an error
// from Publish.
func TestNATSBroker_RefusesATopicWithoutASubject(t *testing.T) {
	b := natsBroker(t, natstest.RunServer(t), "app")
	ch := subscribe(t, b, topicA)

	for name, topic := range map[string]string{"empty": "", "too long": strings.Repeat("x", maxSubject), "too long once escaped": strings.Repeat("/", maxSubject/2)} {
		if err := b.Publish(context.Background(), topic, []byte("x")); err == nil {
			t.Errorf("%s: no error", name)
		}
	}

	publish(t, b, topicA, "still connected")
	expect(t, ch, "still connected")
}

func TestNATSBroker_AServerThatIsAwayFailsTheConstructorAndPing(t *testing.T) {
	s := natstest.RunServer(t)
	b := natsBroker(t, s, "app")
	if err := b.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	s.Shutdown()
	waitFor(t, "the connection to drop", func() bool { return !b.conn.IsConnected() })

	if err := b.Ping(context.Background()); err == nil {
		t.Error("Ping: no error")
	}
	if _, err := NewNATSBroker(context.Background(), NATSOptions{Conn: b.conn, Prefix: "app"}); err == nil {
		t.Error("NewNATSBroker: no error")
	}
	if n := b.conn.NumSubscriptions(); n != 1 {
		t.Errorf("%d subscriptions, want only that of the first broker", n)
	}
}

// Without permission for its subjects a broker would hear nothing, in silence.
func TestNATSBroker_AUserWithoutPermissionFailsTheConstructor(t *testing.T) {
	allowed := &server.SubjectPermission{Allow: []string{"app.>"}}
	s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: server.RANDOM_PORT, NoLog: true, NoSigs: true, Users: []*server.User{
		{Username: "app", Password: "app", Permissions: &server.Permissions{Publish: allowed, Subscribe: allowed}},
	}})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(s.Shutdown)
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("the server is not ready")
	}
	nc, err := nats.Connect("nats://app:app@" + s.Addr().String())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(nc.Close)

	if _, err := NewNATSBroker(context.Background(), NATSOptions{Conn: nc, Prefix: "other"}); err == nil {
		t.Error("another prefix: no error")
	}
	if n := nc.NumSubscriptions(); n != 0 {
		t.Errorf("%d subscriptions left", n)
	}
	if _, err := NewNATSBroker(context.Background(), NATSOptions{Conn: nc, Prefix: "app"}); err != nil {
		t.Errorf("its own prefix: %v", err)
	}
}

// Close leaves the connection to its owner, and so does the end of ctx.
func TestNATSBroker_EndsWithItsContext(t *testing.T) {
	nc := natsConn(t, natstest.RunServer(t))
	ctx, cancel := context.WithCancel(context.Background())
	b, err := NewNATSBroker(ctx, NATSOptions{Conn: nc, Prefix: "app"})
	if err != nil {
		t.Fatalf("NewNATSBroker: %v", err)
	}
	ch := subscribe(t, b, topicA)

	cancel()

	expectClosed(t, ch)
	waitFor(t, "the subscription to end", func() bool { return nc.NumSubscriptions() == 0 })
	if err := natsx.Ping(context.Background(), nc); err != nil {
		t.Errorf("the connection is gone: %v", err)
	}
}
