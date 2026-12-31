package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/appsome/ix/runtime/natsx/natstest"
)

// outbox is a Source in memory. fail, when set, may refuse an event before it is
// published.
type outbox struct {
	lock   sync.Mutex // the lock of the relay
	mu     sync.Mutex
	events []Event
	done   int // events[:done] are published
	fail   func(Event) error
}

func (o *outbox) add(n int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for range n {
		i := len(o.events)
		o.events = append(o.events, Event{
			ID: fmt.Sprintf("00000000-0000-7000-8000-%012d", i), Type: "order.paid", OrgID: org,
			Time: time.Now(), Data: json.RawMessage(fmt.Sprintf(`{"n":%d}`, i)),
		})
	}
}

func (o *outbox) published() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.done
}

func (o *outbox) RelayBatch(ctx context.Context, limit int, publish func(Event) error) (int, error) {
	if !o.lock.TryLock() {
		return 0, nil
	}
	defer o.lock.Unlock()
	o.mu.Lock()
	batch := o.events[o.done:min(o.done+limit, len(o.events))]
	o.mu.Unlock()
	for i, e := range batch {
		err := publish(e)
		if err == nil && o.fail != nil {
			err = o.fail(e)
		}
		if err != nil {
			return i, err
		}
		o.mu.Lock()
		o.done++
		o.mu.Unlock()
	}
	return len(batch), nil
}

func (o *outbox) Unpublished(context.Context) (int64, time.Duration, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return int64(len(o.events) - o.done), 42 * time.Second, nil
}

func relay(t *testing.T, js jetstream.JetStream, o RelayOptions) context.CancelFunc {
	t.Helper()
	if err := EnsureStream(context.Background(), js, StreamConfig{Product: "billing"}); err != nil {
		t.Fatal(err)
	}
	o.Product, o.JetStream = "billing", js
	o.Interval = max(o.Interval, 10*time.Millisecond)
	r, err := NewRelay(o)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = r.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return cancel
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited 15 seconds for %s", what)
		}
	}
}

// checkStream reads the stream: n events of src, in order, as the relay sends them.
func checkStream(t *testing.T, js jetstream.JetStream, src *outbox, n int) {
	t.Helper()
	ctx := context.Background()
	s, _ := js.Stream(ctx, "BILLING_EVENTS")
	info, _ := s.Info(ctx)
	if info.State.Msgs != uint64(n) {
		t.Fatalf("the stream has %d events, want %d", info.State.Msgs, n)
	}
	for i := range n {
		m, err := s.GetMsg(ctx, uint64(i+1))
		if err != nil {
			t.Fatal(err)
		}
		e := src.events[i]
		want, _ := json.Marshal(Envelope("billing", e))
		if m.Subject != NATSSubject("billing", e) || m.Header.Get("Nats-Msg-Id") != e.ID ||
			m.Header.Get("Content-Type") != ContentType || string(m.Data) != string(want) {
			t.Fatalf("message %d: %s %v %s", i+1, m.Subject, m.Header, m.Data)
		}
	}
}

func TestRelayPublishesInOrder(t *testing.T) {
	statsEvery = 0
	t.Cleanup(func() { statsEvery = 10 * time.Second })
	js := connect(t)
	src := &outbox{}
	src.add(250)
	relay(t, js, RelayOptions{Source: src, Batch: 100, Interval: time.Hour})
	waitFor(t, "250 events", func() bool { return src.published() == 250 })
	checkStream(t, js, src, 250)
	if testutil.ToFloat64(unpublished) != 0 || testutil.ToFloat64(oldestUnpublished) != 42 {
		t.Errorf("gauges %v, %v", testutil.ToFloat64(unpublished), testutil.ToFloat64(oldestUnpublished))
	}
}

func TestRelayContinuesAfterAnError(t *testing.T) {
	js := connect(t)
	src := &outbox{}
	src.add(10)
	var once sync.Once
	src.fail = func(e Event) error {
		var err error
		if e.ID == src.events[4].ID {
			once.Do(func() { err = errors.New("refused") })
		}
		return err
	}
	errs := make(chan error, 10)
	relay(t, js, RelayOptions{Source: src, Batch: 100, OnError: func(err error) { errs <- err }})
	if err := <-errs; err.Error() != "refused" {
		t.Errorf("OnError heard %v", err)
	}
	if n := src.published(); n != 4 {
		t.Errorf("%d published after the error, want 4", n)
	}
	waitFor(t, "the rest", func() bool { return src.published() == 10 })
	// The refused one reached the stream before it failed: its second publish is dropped.
	checkStream(t, js, src, 10)
}

func TestRelaySurvivesNATS(t *testing.T) {
	dir := t.TempDir()
	keep := func(o *server.Options) { o.StoreDir = dir }
	s := natstest.RunServer(t, keep)
	port := s.Addr().(*net.TCPAddr).Port
	js := connect(t, s)
	src := &outbox{}
	src.add(50)
	relay(t, js, RelayOptions{Source: src, Batch: 10})
	waitFor(t, "the first 50", func() bool { return src.published() == 50 })

	s.Shutdown()
	s.WaitForShutdown()
	src.add(50)
	time.Sleep(300 * time.Millisecond)
	if n := src.published(); n != 50 {
		t.Fatalf("%d published without a server", n)
	}
	natstest.RunServer(t, keep, func(o *server.Options) { o.Port = port })
	waitFor(t, "the other 50", func() bool { return src.published() == 100 })
	checkStream(t, js, src, 100)
}

func TestRelayWakes(t *testing.T) {
	js := connect(t)
	src := &outbox{}
	wake := make(chan struct{}, 1)
	relay(t, js, RelayOptions{Source: src, Interval: time.Hour, Wake: wake})
	time.Sleep(50 * time.Millisecond) // the first round found nothing
	src.add(1)
	wake <- struct{}{}
	waitFor(t, "the event after the signal", func() bool { return src.published() == 1 })
}

func TestNewRelay(t *testing.T) {
	js := connect(t)
	for _, o := range []RelayOptions{
		{Product: "Billing", Source: &outbox{}, JetStream: js},
		{Product: "billing", JetStream: js},
		{Product: "billing", Source: &outbox{}},
	} {
		if _, err := NewRelay(o); err == nil {
			t.Errorf("%+v is accepted", o)
		}
	}
}
