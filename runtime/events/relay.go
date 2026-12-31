package events

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Source is what the relay needs of the database. The outbox block implements it.
type Source interface {
	// RelayBatch calls publish for up to limit unpublished events in the order of the
	// outbox, inside one transaction that holds the lock of the relay. The events for
	// which publish returned nil are marked published, in that order; the first error
	// stops the batch and is returned, after the earlier ones are marked. When another
	// relay holds the lock it returns 0 and nil at once.
	RelayBatch(ctx context.Context, limit int, publish func(Event) error) (published int, err error)
}

// Stats is what a Source may tell about the events that wait.
type Stats interface {
	// Unpublished returns how many events wait, and how long the oldest has.
	Unpublished(ctx context.Context) (count int64, oldest time.Duration, err error)
}

// Counters of every relay, and what its Source tells with Stats.
var (
	published = promauto.NewCounter(prometheus.CounterOpts{
		Name: "events_published_total",
		Help: "Events of the outbox that the relay published and the stream acknowledged.",
	})
	publishErrors = promauto.NewCounter(prometheus.CounterOpts{
		Name: "events_publish_errors_total",
		Help: "Rounds of the relay that ended in an error; the events wait for the next one.",
	})
	unpublished = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "events_unpublished",
		Help: "Events of the outbox that wait to be published.",
	})
	oldestUnpublished = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "events_oldest_unpublished_seconds",
		Help: "How long the oldest event of the outbox has waited to be published.",
	})
)

// RelayOptions configure NewRelay.
type RelayOptions struct {
	Product   string              // required
	Source    Source              // required
	JetStream jetstream.JetStream // required
	Batch     int                 // events of one round; 0 is 100
	Interval  time.Duration       // wait when there is nothing to do; 0 is 1 second
	// Wake, when set, ends that wait: a signal that new events exist, from LISTEN for
	// example. A full channel is no problem.
	Wake <-chan struct{}
	// OnError hears every failed round. nil logs it.
	OnError func(error)
}

// Relay publishes the events of an outbox to JetStream.
type Relay struct {
	o       RelayOptions
	timeout time.Duration // of one publish
}

// statsEvery is the time between two calls of Stats.
var statsEvery = 10 * time.Second

// NewRelay checks the options.
func NewRelay(o RelayOptions) (*Relay, error) {
	switch {
	case !ValidProduct(o.Product):
		return nil, fmt.Errorf("events: product %q is not 2 to 16 lower-case letters and digits", o.Product)
	case o.Source == nil || o.JetStream == nil:
		return nil, errors.New("events: a relay needs a Source and a JetStream")
	}
	o.Batch = cmp.Or(o.Batch, 100)
	o.Interval = cmp.Or(o.Interval, time.Second)
	if o.OnError == nil {
		o.OnError = func(err error) { log.Printf("events: relay: %v", err) }
	}
	return &Relay{o: o, timeout: 5 * time.Second}, nil
}

// Run publishes until ctx ends, and then returns nil. Every replica of a service may
// run it: the lock of the Source lets one round run at a time.
//
// A round publishes a batch; a full batch is followed by the next at once, otherwise
// Run waits for Wake or Interval. After an error it waits 1 second, then twice as long
// after each further error, up to 30 seconds. An event can reach the stream twice when
// the process ends between its publish and the commit of the round; the stream drops
// the second within its duplicate window, after that consumers see it twice.
func (r *Relay) Run(ctx context.Context) error {
	var backoff time.Duration
	var statsAt time.Time
	for ctx.Err() == nil {
		n, err := r.o.Source.RelayBatch(ctx, r.o.Batch, func(e Event) error { return r.publish(ctx, e) })
		published.Add(float64(n))
		if time.Since(statsAt) >= statsEvery {
			statsAt = time.Now()
			r.updateStats(ctx)
		}
		switch {
		case err != nil && ctx.Err() == nil:
			publishErrors.Inc()
			r.o.OnError(err)
			backoff = min(max(2*backoff, time.Second), 30*time.Second)
			sleep(ctx, backoff, nil)
		case err == nil && n >= r.o.Batch:
			backoff = 0
		default:
			backoff = 0
			sleep(ctx, r.o.Interval, r.o.Wake)
		}
	}
	return nil
}

// publish sends the envelope of e and waits for the acknowledgement of the stream.
func (r *Relay) publish(ctx context.Context, e Event) error {
	body, err := json.Marshal(Envelope(r.o.Product, e))
	if err != nil {
		return fmt.Errorf("event %s: %w", e.ID, err)
	}
	msg := nats.NewMsg(NATSSubject(r.o.Product, e))
	msg.Header.Set("Content-Type", ContentType)
	if e.Traceparent != "" {
		msg.Header.Set("traceparent", e.Traceparent)
	}
	msg.Data = body
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if _, err := r.o.JetStream.PublishMsg(ctx, msg, jetstream.WithMsgID(e.ID)); err != nil {
		return fmt.Errorf("publish event %s to %s: %w", e.ID, msg.Subject, withLastError(r.o.JetStream, err))
	}
	return nil
}

func (r *Relay) updateStats(ctx context.Context) {
	s, ok := r.o.Source.(Stats)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	count, oldest, err := s.Unpublished(ctx)
	if err != nil {
		return // the gauges keep the last values; the next round tries again
	}
	unpublished.Set(float64(count))
	oldestUnpublished.Set(oldest.Seconds())
}

// sleep waits for d, a signal on wake, or the end of ctx.
func sleep(ctx context.Context, d time.Duration, wake <-chan struct{}) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	case <-wake:
	}
}
