package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// events publishes n envelopes of type typ on the stream of "billing".
func publishEvents(t *testing.T, js jetstream.JetStream, typ string, n int) []CloudEvent {
	t.Helper()
	ctx := context.Background()
	if err := EnsureStream(ctx, js, StreamConfig{Product: "billing"}); err != nil {
		t.Fatal(err)
	}
	var out []CloudEvent
	for i := range n {
		e := Event{
			ID: fmt.Sprintf("00000000-0000-7000-8000-%012d", time.Now().UnixNano()%1e12+int64(i)), Type: typ, OrgID: org,
			Actor: "user:ada", Traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
			Time: time.Now(), Data: json.RawMessage(fmt.Sprintf(`{"n":%d}`, i)),
		}
		body, _ := json.Marshal(Envelope("billing", e))
		if _, err := js.Publish(ctx, NATSSubject("billing", e), body); err != nil {
			t.Fatal(err)
		}
		out = append(out, Envelope("billing", e))
	}
	return out
}

type call struct {
	e CloudEvent
	d Delivery
}

// consume runs Consume until the end of the test, and records the calls of h.
func consume(t *testing.T, js jetstream.JetStream, o ConsumeOptions, h Handler) (calls func() []call, stop func()) {
	t.Helper()
	var mu sync.Mutex
	var got []call
	o.JetStream, o.Stream = js, "BILLING_EVENTS"
	if o.Durable == "" {
		o.Durable = "test"
	}
	if o.Backoff == nil {
		o.Backoff = []time.Duration{10 * time.Millisecond}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Consume(ctx, o, func(ctx context.Context, e CloudEvent, d Delivery) error {
			mu.Lock()
			got = append(got, call{e, d})
			mu.Unlock()
			return h(ctx, e, d)
		})
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
	}
	t.Cleanup(stop)
	return func() []call {
		mu.Lock()
		defer mu.Unlock()
		return append([]call(nil), got...)
	}, stop
}

func ok(context.Context, CloudEvent, Delivery) error { return nil }

// settle waits until the consumer has nothing pending or unacknowledged.
func settle(t *testing.T, js jetstream.JetStream, durable string) {
	t.Helper()
	waitFor(t, "the consumer to settle", func() bool {
		c, err := js.Consumer(context.Background(), "BILLING_EVENTS", durable)
		if err != nil {
			return false
		}
		info, err := c.Info(context.Background())
		return err == nil && info.NumPending == 0 && info.NumAckPending == 0 && info.NumRedelivered == 0
	})
}

func TestConsumeInOrder(t *testing.T) {
	js := connect(t)
	sent := publishEvents(t, js, "order.paid", 10)
	var actor, traceparent atomic.Value
	calls, _ := consume(t, js, ConsumeOptions{StartFrom: All}, func(ctx context.Context, _ CloudEvent, _ Delivery) error {
		actor.Store(ActorFrom(ctx))
		traceparent.Store(TraceparentFrom(ctx))
		return nil
	})
	waitFor(t, "10 events", func() bool { return len(calls()) == 10 })
	for i, c := range calls() {
		if c.e.ID != sent[i].ID || c.d.Delivered != 1 || c.d.Sequence != uint64(i+1) || c.d.Stream != "BILLING_EVENTS" {
			t.Errorf("call %d: %+v", i, c)
		}
	}
	if actor.Load() != "user:ada" || traceparent.Load() != sent[0].Traceparent {
		t.Errorf("context: actor %v, traceparent %v", actor.Load(), traceparent.Load())
	}
	settle(t, js, "test")
}

func TestConsumeRetries(t *testing.T) {
	js := connect(t)
	publishEvents(t, js, "order.paid", 1)
	calls, _ := consume(t, js, ConsumeOptions{StartFrom: All}, func(_ context.Context, _ CloudEvent, d Delivery) error {
		if d.Delivered < 3 {
			return errors.New("not yet")
		}
		return nil
	})
	waitFor(t, "3 deliveries", func() bool { return len(calls()) == 3 })
	settle(t, js, "test")
	for i, c := range calls() {
		if c.d.Delivered != i+1 {
			t.Errorf("call %d: delivered %d", i, c.d.Delivered)
		}
	}
}

func TestConsumeGivesUp(t *testing.T) {
	js := connect(t)
	publishEvents(t, js, "order.paid", 1)
	var dead atomic.Int32
	calls, _ := consume(t, js, ConsumeOptions{
		StartFrom: All, MaxDeliver: 3,
		OnDead: func(_ context.Context, raw []byte, _ nats.Header, err error) { dead.Add(1) },
	}, func(context.Context, CloudEvent, Delivery) error { return errors.New("never") })
	waitFor(t, "OnDead", func() bool { return dead.Load() == 1 })
	time.Sleep(200 * time.Millisecond)
	if n := len(calls()); n != 3 || dead.Load() != 1 {
		t.Errorf("%d calls, OnDead %d times", n, dead.Load())
	}
}

func TestConsumeDropsWhatIsNotAnEvent(t *testing.T) {
	js := connect(t)
	publishEvents(t, js, "order.paid", 0)
	ctx := context.Background()
	for _, body := range []string{`not json`, `{"specversion":"0.3","id":"1"}`, `{"specversion":"1.0"}`} {
		if _, err := js.Publish(ctx, "billing.order.paid."+org, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	var dead atomic.Int32
	calls, _ := consume(t, js, ConsumeOptions{
		StartFrom: All,
		OnDead:    func(context.Context, []byte, nats.Header, error) { dead.Add(1) },
	}, ok)
	waitFor(t, "3 dropped", func() bool { return dead.Load() == 3 })
	settle(t, js, "test")
	if len(calls()) != 0 {
		t.Errorf("the handler got %d", len(calls()))
	}
}

func TestConsumeSkipAndPanic(t *testing.T) {
	js := connect(t)
	publishEvents(t, js, "order.paid", 2)
	var panicked atomic.Bool
	calls, _ := consume(t, js, ConsumeOptions{StartFrom: All}, func(_ context.Context, e CloudEvent, _ Delivery) error {
		if string(e.Data) == `{"n":0}` {
			return fmt.Errorf("not mine: %w", ErrSkip)
		}
		if !panicked.Swap(true) {
			panic("boom")
		}
		return nil
	})
	waitFor(t, "3 calls", func() bool { return len(calls()) == 3 })
	settle(t, js, "test")
	if c := calls(); c[0].d.Delivered != 1 || c[2].d.Delivered != 2 {
		t.Errorf("calls %+v", c)
	}
}

func TestConsumeContinuesAfterARestart(t *testing.T) {
	js := connect(t)
	sent := publishEvents(t, js, "order.paid", 3)
	calls, stop := consume(t, js, ConsumeOptions{StartFrom: All}, ok)
	waitFor(t, "3 events", func() bool { return len(calls()) == 3 })
	settle(t, js, "test")
	stop()

	sent = append(sent, publishEvents(t, js, "order.paid", 2)...)
	// StartFrom New is ignored for a consumer that exists.
	calls, _ = consume(t, js, ConsumeOptions{StartFrom: New}, ok)
	waitFor(t, "2 more", func() bool { return len(calls()) == 2 })
	settle(t, js, "test")
	if c := calls(); c[0].e.ID != sent[3].ID || c[1].e.ID != sent[4].ID {
		t.Errorf("after the restart: %s, %s", c[0].e.ID, c[1].e.ID)
	}
}

func TestConsumeStartsWithNewEvents(t *testing.T) {
	js := connect(t)
	publishEvents(t, js, "order.paid", 3)
	calls, _ := consume(t, js, ConsumeOptions{}, ok)
	time.Sleep(200 * time.Millisecond)
	sent := publishEvents(t, js, "order.paid", 1)
	waitFor(t, "the new event", func() bool { return len(calls()) == 1 })
	if c := calls(); c[0].e.ID != sent[0].ID {
		t.Errorf("got %s", c[0].e.ID)
	}
}

func TestConsumeSlowHandler(t *testing.T) {
	js := connect(t)
	publishEvents(t, js, "order.paid", 1)
	calls, _ := consume(t, js, ConsumeOptions{StartFrom: All, AckWait: 300 * time.Millisecond}, func(context.Context, CloudEvent, Delivery) error {
		time.Sleep(time.Second)
		return nil
	})
	waitFor(t, "the call", func() bool { return len(calls()) == 1 })
	settle(t, js, "test")
	time.Sleep(400 * time.Millisecond)
	if n := len(calls()); n != 1 {
		t.Errorf("%d calls of a slow handler", n)
	}
}

// An event that waits behind a slow handler is not delivered again meanwhile.
func TestConsumeEventsThatWait(t *testing.T) {
	js := connect(t)
	publishEvents(t, js, "order.paid", 3)
	calls, _ := consume(t, js, ConsumeOptions{StartFrom: All, AckWait: 300 * time.Millisecond}, func(context.Context, CloudEvent, Delivery) error {
		time.Sleep(500 * time.Millisecond)
		return nil
	})
	waitFor(t, "3 calls", func() bool { return len(calls()) >= 3 })
	settle(t, js, "test")
	time.Sleep(400 * time.Millisecond)
	for _, c := range calls() {
		if c.d.Delivered != 1 || len(calls()) != 3 {
			t.Fatalf("%d calls for 3 events, one of them delivery %d", len(calls()), c.d.Delivered)
		}
	}
}

func TestConsumeMakesAGoneConsumerAgain(t *testing.T) {
	remake = 20 * time.Millisecond
	t.Cleanup(func() { remake = 5 * time.Second })
	js := connect(t)
	publishEvents(t, js, "order.paid", 1)
	calls, _ := consume(t, js, ConsumeOptions{StartFrom: All}, ok)
	waitFor(t, "the first event", func() bool { return len(calls()) == 1 })
	if err := js.DeleteConsumer(context.Background(), "BILLING_EVENTS", "test"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the consumer again", func() bool {
		_, err := js.Consumer(context.Background(), "BILLING_EVENTS", "test")
		return err == nil
	})
	publishEvents(t, js, "order.paid", 1)
	// StartFrom All: the first event comes again too.
	waitFor(t, "the events after the consumer was gone", func() bool { return len(calls()) == 3 })
}

func TestConsumeFilters(t *testing.T) {
	js := connect(t)
	publishEvents(t, js, "order.paid", 2)
	publishEvents(t, js, "invoice.sent", 2)
	calls, _ := consume(t, js, ConsumeOptions{StartFrom: All, Filters: []string{"billing.invoice.>"}}, ok)
	waitFor(t, "2 events", func() bool { return len(calls()) == 2 })
	settle(t, js, "test")
	for _, c := range calls() {
		if c.e.Type != "billing.invoice.sent" {
			t.Errorf("got %s", c.e.Type)
		}
	}
}

// seen is an Inbox in memory.
type seen struct {
	mu  sync.Mutex
	ids map[string]bool
}

func (s *seen) Do(ctx context.Context, consumer, id string, fn func(context.Context) error) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ids[consumer+"/"+id] {
		return false, nil
	}
	if err := fn(ctx); err != nil {
		return false, err
	}
	s.ids[consumer+"/"+id] = true
	return true, nil
}

func TestConsumeWithAnInbox(t *testing.T) {
	js := connect(t)
	sent := publishEvents(t, js, "order.paid", 2)
	inbox := &seen{ids: map[string]bool{"test/" + sent[0].ID: true}}
	calls, _ := consume(t, js, ConsumeOptions{StartFrom: All, Inbox: inbox}, ok)
	waitFor(t, "1 call", func() bool { return len(calls()) == 1 })
	settle(t, js, "test")
	if c := calls(); len(c) != 1 || c[0].e.ID != sent[1].ID {
		t.Errorf("calls %+v", c)
	}
}

func TestConsumeConcurrently(t *testing.T) {
	js := connect(t)
	publishEvents(t, js, "order.paid", 4)
	var now, most atomic.Int32
	calls, _ := consume(t, js, ConsumeOptions{StartFrom: All, Concurrency: 4}, func(context.Context, CloudEvent, Delivery) error {
		n := now.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(200 * time.Millisecond)
		now.Add(-1)
		return nil
	})
	waitFor(t, "4 calls", func() bool { return len(calls()) == 4 })
	settle(t, js, "test")
	if most.Load() < 2 {
		t.Errorf("at most %d at once", most.Load())
	}
}

func TestConsumeLetsHandlersFinish(t *testing.T) {
	js := connect(t)
	publishEvents(t, js, "order.paid", 1)
	started, finished := make(chan struct{}), make(chan error, 1)
	_, stop := consume(t, js, ConsumeOptions{StartFrom: All}, func(ctx context.Context, _ CloudEvent, _ Delivery) error {
		close(started)
		time.Sleep(300 * time.Millisecond)
		finished <- ctx.Err()
		return nil
	})
	<-started
	stop()
	select {
	case err := <-finished:
		if err != nil {
			t.Errorf("the handler's context ended: %v", err)
		}
	default:
		t.Error("Consume returned before the handler finished")
	}
}

func TestConsumeOptions(t *testing.T) {
	js := connect(t)
	for _, o := range []ConsumeOptions{
		{Stream: "S", Durable: "d"},
		{JetStream: js, Durable: "d"},
		{JetStream: js, Stream: "S", Durable: "a.b"},
		{JetStream: js, Stream: "S"},
	} {
		if err := Consume(context.Background(), o, ok); err == nil {
			t.Errorf("%+v is accepted", o)
		}
	}
	if _, err := NewConsumer(context.Background(), ConsumeOptions{JetStream: js, Stream: "S", Durable: "d"}, nil); err == nil {
		t.Error("no handler is accepted")
	}
	// A stream that does not exist is an error before Run.
	if _, err := NewConsumer(context.Background(), ConsumeOptions{JetStream: js, Stream: "NONE", Durable: "d"}, ok); err == nil {
		t.Error("a stream that does not exist is accepted")
	}
}
