package pubsub

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/appsome/ix/runtime/natsx/natstest"
)

// backend is one running server that brokers share, as processes of one
// deployment do.
type backend struct {
	broker     func(prefix string) Broker
	stop, back func()
}

// eachBackend runs test against every server a broker can use.
func eachBackend(t *testing.T, test func(t *testing.T, on backend)) {
	t.Run("redis", func(t *testing.T) {
		s := miniredis.RunT(t)
		test(t, backend{
			broker: func(prefix string) Broker { return redisBroker(t, s, prefix) },
			stop:   s.Close,
			back: func() {
				if err := s.Restart(); err != nil {
					t.Fatalf("Restart: %v", err)
				}
			},
		})
	})
	t.Run("nats", func(t *testing.T) {
		s := natstest.RunServer(t)
		port := s.Addr().(*net.TCPAddr).Port
		test(t, backend{
			broker: func(prefix string) Broker { return natsBroker(t, s, prefix) },
			stop: func() {
				s.Shutdown()
				s.WaitForShutdown()
			},
			back: func() {
				natstest.RunServer(t, func(o *server.Options) { o.Port = port })
			},
		})
	})
}

func subscribe(t *testing.T, b Broker, topic string) <-chan []byte {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, err := b.Subscribe(ctx, topic)
	if err != nil {
		t.Fatalf("Subscribe %s: %v", topic, err)
	}
	return ch
}

func expect(t *testing.T, ch <-chan []byte, want string) {
	t.Helper()
	select {
	case got := <-ch:
		if string(got) != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no payload, want %q", want)
	}
}

func expectNothing(t *testing.T, ch <-chan []byte) {
	t.Helper()
	select {
	case got := <-ch:
		t.Fatalf("got %q, want nothing", got)
	case <-time.After(200 * time.Millisecond):
	}
}

func expectClosed(t *testing.T, ch <-chan []byte) {
	t.Helper()
	select {
	case got, open := <-ch:
		if open {
			t.Fatalf("got %q, want a closed channel", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("subscriber channel still open")
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func publish(t *testing.T, b Broker, topic, payload string) {
	t.Helper()
	if err := b.Publish(context.Background(), topic, []byte(payload)); err != nil {
		t.Fatalf("Publish %s: %v", topic, err)
	}
}

// Two brokers stand for two processes; each subscriber gets the payload exactly
// once, the publisher's own included.
func TestBrokers_APublishReachesEveryProcessOnce(t *testing.T) {
	eachBackend(t, func(t *testing.T, on backend) {
		a, b := on.broker("app"), on.broker("app")
		onA, onB := subscribe(t, a, topicA), subscribe(t, b, topicA)

		sent, arrived := testutil.ToFloat64(published.WithLabelValues(topicA)), testutil.ToFloat64(received.WithLabelValues(topicA))

		publish(t, a, topicA, `{"id":1}`)

		expect(t, onA, `{"id":1}`)
		expect(t, onB, `{"id":1}`)
		expectNothing(t, onA)
		expectNothing(t, onB)
		if n := testutil.ToFloat64(published.WithLabelValues(topicA)) - sent; n != 1 {
			t.Errorf("counted %v published, want 1", n)
		}
		if n := testutil.ToFloat64(received.WithLabelValues(topicA)) - arrived; n != 2 {
			t.Errorf("counted %v received, want 2: one in each process", n)
		}
	})
}

// A counter for every id would grow until the restart.
func TestBrokers_TopicsWithIDsShareACounter(t *testing.T) {
	eachBackend(t, func(t *testing.T, on backend) {
		b := on.broker("app")
		onLast := subscribe(t, b, "visit:3")
		sent, arrived := testutil.ToFloat64(published.WithLabelValues("visit")), testutil.ToFloat64(received.WithLabelValues("visit"))

		for _, topic := range []string{"visit:1", "visit:2", "visit:3"} {
			publish(t, b, topic, topic)
		}
		expect(t, onLast, "visit:3")

		if n := testutil.ToFloat64(published.WithLabelValues("visit")) - sent; n != 3 {
			t.Errorf("counted %v published, want 3", n)
		}
		if n := testutil.ToFloat64(received.WithLabelValues("visit")) - arrived; n != 3 {
			t.Errorf("counted %v received, want 3", n)
		}
	})
}

// Topics hold tenant and object ids, so one that looks like another, or like a
// wildcard of the server, still reaches its own subscribers only.
func TestBrokers_ATopicReachesOnlyItsSubscribers(t *testing.T) {
	topics := []string{
		topicA, topicB, "session:42", "org/1/events", "org.1.events", "org.1", "org.*", "org.>", "*", ">",
		"a b", "a_b", "a+b", "a%20b", "A b", "zażółć", ".", "..", "a\r\nb",
	}
	eachBackend(t, func(t *testing.T, on backend) {
		a, b := on.broker("app"), on.broker("app")
		channels := map[string]<-chan []byte{}
		for _, topic := range topics {
			channels[topic] = subscribe(t, b, topic)
		}

		for _, topic := range topics {
			publish(t, a, topic, topic)
		}

		for _, topic := range topics {
			expect(t, channels[topic], topic)
		}
		time.Sleep(200 * time.Millisecond)
		for topic, ch := range channels {
			if n := len(ch); n != 0 {
				t.Errorf("%q got %d payloads of other topics", topic, n)
			}
		}
	})
}

func TestBrokers_DeploymentsSharingAServerDoNotHearEachOther(t *testing.T) {
	eachBackend(t, func(t *testing.T, on backend) {
		staging, production := on.broker("staging"), on.broker("production")
		onProduction := subscribe(t, production, topicA)

		publish(t, staging, topicA, "staging")

		expectNothing(t, onProduction)
	})
}

// The client subscribes again on its own; pubsub_connected follows the server
// down and back up.
func TestBrokers_DeliverAgainAfterTheServerComesBack(t *testing.T) {
	eachBackend(t, func(t *testing.T, on backend) {
		a, b := on.broker("app"), on.broker("app")
		onB := subscribe(t, b, topicA)

		on.stop()
		waitFor(t, "pubsub_connected 0 while the server is down", func() bool { return testutil.ToFloat64(connected) == 0 })
		on.back()
		waitFor(t, "pubsub_connected 1 once the server is back", func() bool { return testutil.ToFloat64(connected) == 1 })

		// The listener resubscribes a moment after the connection returns: the
		// payload is published until it arrives, as at-most-once delivery allows.
		waitFor(t, "a payload after the server came back", func() bool {
			if err := a.Publish(context.Background(), topicA, []byte("again")); err != nil {
				t.Logf("Publish while reconnecting: %v", err)
			}
			select {
			case got := <-onB:
				if string(got) != "again" {
					t.Fatalf("got %q", got)
				}
				return true
			case <-time.After(100 * time.Millisecond):
				return false
			}
		})
	})
}

func TestBrokers_CloseClosesSubscribersAndRefusesPublish(t *testing.T) {
	eachBackend(t, func(t *testing.T, on backend) {
		b := on.broker("app")
		ch := subscribe(t, b, topicA)

		if err := b.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := b.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}

		expectClosed(t, ch)
		if err := b.Publish(context.Background(), topicA, []byte("x")); err == nil {
			t.Fatal("Publish after Close: no error")
		}
	})
}
