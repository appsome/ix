package events

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Handler handles one event. nil or ErrSkip acknowledges it; another error makes
// JetStream deliver it again later.
type Handler func(ctx context.Context, e CloudEvent, d Delivery) error

// ErrSkip, returned by a Handler, acknowledges an event that it does not handle.
var ErrSkip = errors.New("events: skip")

// Delivery tells where an event comes from.
type Delivery struct {
	Stream    string
	Sequence  uint64 // in the stream
	Delivered int    // 1 the first time
	Subject   string
}

// Inbox lets a handler see an event once, also when JetStream delivers it twice. The
// outbox block implements it on PostgreSQL.
type Inbox interface {
	// Do runs fn unless the consumer has handled the event before; then it returns
	// false. When fn fails, the event counts as not handled.
	Do(ctx context.Context, consumer, eventID string, fn func(ctx context.Context) error) (ran bool, err error)
}

// StartPosition is where a new consumer starts.
type StartPosition int

const (
	New StartPosition = iota // the events that arrive from now on
	All                      // every event the stream still has
)

// ConsumeOptions configure Consume.
type ConsumeOptions struct {
	JetStream jetstream.JetStream // required
	Stream    string              // required
	// Durable names the consumer: [A-Za-z0-9_-], 1 to 64. The replicas that use the
	// same name share the events.
	Durable string
	Filters []string // subjects; none is every event of the stream
	// Concurrency is how many events one process handles at once; 0 is 1. With 1 a
	// process handles its events in the order of the stream, except that one delivered
	// again comes after those that arrived meanwhile. Processes that share the durable
	// name share the events, and handle theirs at the same time: there is no order
	// between them.
	Concurrency int
	AckWait     time.Duration   // time to handle one event before it is delivered again; 0 is 30 seconds
	Backoff     []time.Duration // waits after the 1st, 2nd… failure, the last for the rest; nil is 1s, 5s, 30s, 2m
	MaxDeliver  int             // deliveries before OnDead; 0 is 100, about three hours with the default Backoff
	// OnDead hears an event that cannot be decoded, or that failed MaxDeliver times. The
	// event is not delivered again. nil logs it.
	OnDead    func(ctx context.Context, raw []byte, headers nats.Header, err error)
	Inbox     Inbox         // optional: see Inbox
	StartFrom StartPosition // only when the consumer is created
}

var durablePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Consume is NewConsumer and Run.
func Consume(ctx context.Context, o ConsumeOptions, h Handler) error {
	c, err := NewConsumer(ctx, o, h)
	if err != nil {
		return err
	}
	return c.Run(ctx)
}

// Consumer hands the events of a durable consumer to a handler.
type Consumer struct {
	o        ConsumeOptions
	h        Handler
	consumer jetstream.Consumer
}

// NewConsumer creates the durable consumer, or changes an existing one to the options
// (except StartFrom). An error says that the options, the stream or the rights are
// wrong, before any event is taken.
func NewConsumer(ctx context.Context, o ConsumeOptions, h Handler) (*Consumer, error) {
	if o.JetStream == nil || o.Stream == "" || h == nil || !durablePattern.MatchString(o.Durable) {
		return nil, fmt.Errorf("events: a consumer needs a JetStream, a stream, a handler and a durable name of 1 to 64 letters, digits, _ or -, not %q", o.Durable)
	}
	o.Concurrency = max(o.Concurrency, 1)
	o.AckWait = cmp.Or(o.AckWait, 30*time.Second)
	if len(o.Backoff) == 0 {
		o.Backoff = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second, 2 * time.Minute}
	}
	o.MaxDeliver = cmp.Or(o.MaxDeliver, 100)
	if o.OnDead == nil {
		o.OnDead = func(_ context.Context, raw []byte, _ nats.Header, err error) {
			log.Printf("events: %s drops an event: %v (%.200s)", o.Durable, err, raw)
		}
	}

	consumer, err := ensureConsumer(ctx, o)
	if err != nil {
		return nil, err
	}
	return &Consumer{o: o, h: h, consumer: consumer}, nil
}

// Run hands every event to the handler until ctx ends. Then it stops taking events,
// lets the handlers that run finish for up to AckWait, and returns nil.
//
// The context of the handler carries the actor and the traceparent of the event, so an
// event that the handler records continues them. While the handler runs, JetStream is
// told so every third of AckWait. A panic in the handler counts as an error, and every
// error is logged.
//
// When the server loses the consumer, as when somebody deletes it or its stream, Run
// makes it again from the options: with StartFrom New the events until then are not
// delivered.
func (r *Consumer) Run(ctx context.Context) error {
	o := r.o
	// The handlers outlive ctx by up to AckWait.
	hctx, stopHandlers := context.WithCancel(context.WithoutCancel(ctx))
	defer stopHandlers()
	c := &consuming{o: o, h: r.h, ctx: hctx, slots: make(chan struct{}, o.Concurrency)}
	for consumer := r.consumer; ; {
		// Take no more events than are handled at once: the time of AckWait runs for
		// an event that waits in this process, and it would be delivered again.
		cc, err := consumer.Consume(c.receive, jetstream.PullMaxMessages(o.Concurrency), jetstream.ConsumeErrHandler(func(_ jetstream.ConsumeContext, err error) {
			if ctx.Err() == nil && !errors.Is(err, jetstream.ErrNoHeartbeat) {
				log.Printf("events: %s: %v", o.Durable, err)
			}
		}))
		if err != nil {
			return fmt.Errorf("events: consume with %s: %w", o.Durable, withLastError(o.JetStream, err))
		}
		select {
		case <-ctx.Done():
			cc.Stop()
		case <-cc.Closed(): // the consumer is gone
		}
		for consumer = nil; consumer == nil && ctx.Err() == nil; {
			select {
			case <-ctx.Done():
			case <-time.After(remake):
				if consumer, err = ensureConsumer(ctx, o); err != nil {
					log.Printf("%v", err)
				} else {
					log.Printf("events: the consumer %s of %s was gone and is made again", o.Durable, o.Stream)
				}
			}
		}
		if consumer != nil {
			continue
		}
		done := make(chan struct{})
		go func() {
			<-cc.Closed() // no message is received after this, so Wait cannot race an Add
			c.running.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(o.AckWait):
		}
		return nil
	}
}

// remake is the wait before a consumer that is gone is made again.
var remake = 5 * time.Second

func ensureConsumer(ctx context.Context, o ConsumeOptions) (jetstream.Consumer, error) {
	cfg := jetstream.ConsumerConfig{
		Durable:        o.Durable,
		FilterSubjects: o.Filters,
		AckPolicy:      jetstream.AckExplicitPolicy,
		DeliverPolicy:  jetstream.DeliverNewPolicy,
		AckWait:        o.AckWait,
		MaxDeliver:     o.MaxDeliver,
		MaxAckPending:  max(1000, o.Concurrency),
	}
	if o.StartFrom == All {
		cfg.DeliverPolicy = jetstream.DeliverAllPolicy
	}
	// The server refuses to change where a consumer starts.
	if old, err := o.JetStream.Consumer(ctx, o.Stream, o.Durable); err == nil {
		was := old.CachedInfo().Config
		cfg.DeliverPolicy, cfg.OptStartSeq, cfg.OptStartTime = was.DeliverPolicy, was.OptStartSeq, was.OptStartTime
	} else if !errors.Is(err, jetstream.ErrConsumerNotFound) {
		return nil, fmt.Errorf("events: consumer %s of %s: %w", o.Durable, o.Stream, withLastError(o.JetStream, err))
	}
	consumer, err := o.JetStream.CreateOrUpdateConsumer(ctx, o.Stream, cfg)
	if err != nil {
		return nil, fmt.Errorf("events: consumer %s of %s: %w", o.Durable, o.Stream, withLastError(o.JetStream, err))
	}
	return consumer, nil
}

type consuming struct {
	o       ConsumeOptions
	h       Handler
	ctx     context.Context
	slots   chan struct{} // one per event handled now
	running sync.WaitGroup
}

// receive is called for one message at a time. With Concurrency 1 it handles the
// message itself, so the next waits; otherwise it waits for a free slot.
func (c *consuming) receive(msg jetstream.Msg) {
	c.slots <- struct{}{}
	c.running.Add(1)
	if cap(c.slots) == 1 {
		c.handle(msg)
		return
	}
	go c.handle(msg)
}

func (c *consuming) handle(msg jetstream.Msg) {
	defer func() { <-c.slots; c.running.Done() }()
	ctx := c.ctx
	var e CloudEvent
	if err := json.Unmarshal(msg.Data(), &e); err != nil || e.SpecVersion != "1.0" || e.ID == "" {
		c.o.OnDead(ctx, msg.Data(), msg.Headers(), fmt.Errorf("not a CloudEvent 1.0 with an id (%v)", err))
		_ = msg.Term()
		return
	}
	d := Delivery{Subject: msg.Subject(), Delivered: 1}
	if md, err := msg.Metadata(); err == nil {
		d.Stream, d.Sequence, d.Delivered = md.Stream, md.Sequence.Stream, int(md.NumDelivered)
	}
	ctx = WithTraceparent(WithActor(ctx, e.Actor), e.Traceparent)

	stop := c.keepAlive(msg)
	err := c.run(ctx, e, d)
	stop()
	switch {
	case err == nil || errors.Is(err, ErrSkip):
		_ = msg.Ack()
	case d.Delivered >= c.o.MaxDeliver:
		c.o.OnDead(ctx, msg.Data(), msg.Headers(), fmt.Errorf("delivered %d times: %w", d.Delivered, err))
		_ = msg.Term()
	default:
		wait := c.o.Backoff[min(d.Delivered, len(c.o.Backoff))-1]
		log.Printf("events: %s: delivery %d of %d of the event %s failed, the next in %s: %v", c.o.Durable, d.Delivered, c.o.MaxDeliver, e.ID, wait, err)
		_ = msg.NakWithDelay(wait)
	}
}

// run calls the handler, through the inbox when there is one.
func (c *consuming) run(ctx context.Context, e CloudEvent, d Delivery) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	if c.o.Inbox == nil {
		return c.h(ctx, e, d)
	}
	_, err = c.o.Inbox.Do(ctx, c.o.Durable, e.ID, func(ctx context.Context) error { return c.h(ctx, e, d) })
	return err
}

// keepAlive tells JetStream every third of AckWait that the message is being handled.
func (c *consuming) keepAlive(msg jetstream.Msg) (stop func()) {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(c.o.AckWait / 3)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				_ = msg.InProgress()
			}
		}
	}()
	return func() { close(done) }
}
