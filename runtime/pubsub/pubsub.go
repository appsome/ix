// Package pubsub provides an in-process publish/subscribe broker plus
// optional Postgres LISTEN/NOTIFY, Redis and NATS drivers. It backs gqlgen GraphQL
// subscriptions and lets sibling processes reach each other's subscribers.
//
// Callers Publish a payload to a topic and Subscribe to receive a fan-out copy
// of every payload published on that topic until the supplied context is
// cancelled. The broker is goroutine-safe; a slow subscriber cannot block
// others — payloads destined for a full subscriber channel are dropped after a
// non-blocking attempt and counted (pubsub_dropped_total).
//
// No domain-specific topic constants are defined here: topics are plain strings
// the project owns. Put an id after a colon ("session:42"): the counters are by
// the part before it, and grow with the number of ids otherwise.
package pubsub

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// Broker is the surface a Subscription resolver depends on. The in-process
// implementation is the default; PostgresBroker, RedisBroker and NATSBroker
// compose it with a listening goroutine so publishers in sibling processes reach
// subscribers via NOTIFY, Redis PUBLISH or a NATS subject.
type Broker interface {
	// Publish fans payload out to every active subscriber on topic.
	Publish(ctx context.Context, topic string, payload []byte) error
	// Subscribe returns a buffered channel emitting one entry per payload
	// published on topic. The channel closes when ctx is cancelled or the
	// broker shuts down. A backed-up subscriber drops new payloads rather
	// than blocking the publisher.
	Subscribe(ctx context.Context, topic string) (<-chan []byte, error)
	// Close releases broker resources. Safe to call multiple times.
	Close() error
}

// defaultSubscriberBuffer is the per-subscriber channel size — large enough to
// absorb a burst without spilling, bounded for many concurrent subscribers.
const defaultSubscriberBuffer = 64

// InProcessBroker fans payloads out to in-memory subscribers. Publish never
// blocks: when a subscriber's channel is full the payload is dropped for that
// subscriber only.
type InProcessBroker struct {
	mu          sync.RWMutex
	subscribers map[string]map[*subscriber]struct{}
	closed      atomic.Bool
}

type subscriber struct {
	ch chan []byte
}

// NewInProcessBroker constructs an empty broker.
func NewInProcessBroker() *InProcessBroker {
	return &InProcessBroker{
		subscribers: make(map[string]map[*subscriber]struct{}),
	}
}

// Publish forwards payload to every subscriber on topic. Always returns nil;
// the error in the signature keeps PostgresBroker shape-compatible.
func (b *InProcessBroker) Publish(ctx context.Context, topic string, payload []byte) error {
	if b.closed.Load() {
		return nil
	}
	if ctx != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
	}
	count(published, topic)
	b.deliver(topic, payload)
	return nil
}

// deliver hands payload to every local subscriber on topic: Publish's fan-out,
// and the path a payload from Redis, NATS or Postgres takes, which is counted as
// received rather than published.
//
// The sends run under the read lock. unsubscribe and Close close a
// subscriber's channel under the write lock, so a send never meets a channel
// that was closed meanwhile; until this the sends ran on a snapshot taken
// under the lock and released, and a publish that overlapped a subscriber's
// cancellation raced the close, which can panic the publisher. The sends are
// non-blocking (the select's default drops the payload), so holding the lock
// never waits on a slow subscriber, which is what the snapshot was for.
func (b *InProcessBroker) deliver(topic string, payload []byte) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed.Load() {
		// Close emptied the map under the write lock; nothing to send to.
		return
	}
	for s := range b.subscribers[topic] {
		select {
		case s.ch <- payload:
		default:
			// Drop for this subscriber rather than blocking publishers,
			// counted so a subscriber that falls behind is visible.
			count(dropped, topic)
		}
	}
}

// Subscribe registers a new subscriber on topic and returns its receive
// channel. The channel closes when ctx is cancelled or Close is called.
func (b *InProcessBroker) Subscribe(ctx context.Context, topic string) (<-chan []byte, error) {
	if b.closed.Load() {
		ch := make(chan []byte)
		close(ch)
		return ch, nil
	}

	s := &subscriber{ch: make(chan []byte, defaultSubscriberBuffer)}

	b.mu.Lock()
	if _, ok := b.subscribers[topic]; !ok {
		b.subscribers[topic] = make(map[*subscriber]struct{})
	}
	b.subscribers[topic][s] = struct{}{}
	b.mu.Unlock()

	go func() {
		<-ctx.Done()
		b.unsubscribe(topic, s)
	}()

	return s.ch, nil
}

func (b *InProcessBroker) unsubscribe(topic string, s *subscriber) {
	b.mu.Lock()
	if subs, ok := b.subscribers[topic]; ok {
		if _, present := subs[s]; present {
			delete(subs, s)
			close(s.ch)
		}
		if len(subs) == 0 {
			delete(b.subscribers, topic)
		}
	}
	b.mu.Unlock()
}

// Close marks the broker shut and closes every active subscriber channel.
// Subsequent Publish calls return nil and Subscribe returns a closed channel.
func (b *InProcessBroker) Close() error {
	if !b.closed.CompareAndSwap(false, true) {
		return nil
	}

	b.mu.Lock()
	for topic, subs := range b.subscribers {
		for s := range subs {
			close(s.ch)
		}
		delete(b.subscribers, topic)
	}
	b.mu.Unlock()
	return nil
}

const defaultPingInterval = 15 * time.Second

// watch pings the server of a broker every interval: pubsub_connected follows
// the answer, and a lost or regained connection is logged once (PUBSUB003,
// PUBSUB004).
func watch(ctx context.Context, closed <-chan struct{}, interval time.Duration, server string, ping func(context.Context) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	up := true
	for {
		select {
		case <-closed:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := ping(ctx)
			switch {
			case err != nil && up:
				up = false
				connected.Set(0)
				log.Printf("PUBSUB003: %s unreachable, payloads published until it is back can be lost: %v", server, err)
			case err == nil && !up:
				up = true
				connected.Set(1)
				log.Printf("PUBSUB004: %s reachable again", server)
			}
		}
	}
}
