package pubsub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/appsome/ix/runtime/natsx"
)

// NATSOptions configure NewNATSBroker.
type NATSOptions struct {
	// Conn is the connection to use, as natsx.Connect returns it. Required. It is
	// the caller's: Close leaves it open.
	Conn *nats.Conn
	// Prefix namespaces the subjects, so deployments sharing one NATS do not hear
	// each other: "app" for subjects like app.session%3A42. Required.
	Prefix string
	// PingInterval is how often the broker checks NATS to keep
	// pubsub_connected true and to log a lost or regained connection.
	// 0 uses 15s.
	PingInterval time.Duration
}

// NATSBroker wraps an InProcessBroker with a core NATS subscription. Publish
// sends to the subject of the topic, so subscribers in this process and in every
// peer process with the same prefix receive the payload; the in-process broker
// fans it out to local subscribers when the message comes back, so a local
// subscriber never gets it twice.
//
// Delivery is at most once: NATS keeps nothing, and a payload published
// while a listener is disconnected is lost to it. Subscribers treat a payload
// as a hint and read the state it names from its owner.
type NATSBroker struct {
	local  *InProcessBroker
	conn   *nats.Conn
	sub    *nats.Subscription
	prefix string // with the dot

	closed chan struct{}
	once   sync.Once
}

// NewNATSBroker subscribes to every subject under opts.Prefix and returns once
// the server has accepted the subscription. The broker runs until ctx is
// cancelled or Close is called.
func NewNATSBroker(ctx context.Context, opts NATSOptions) (*NATSBroker, error) {
	if opts.Conn == nil {
		return nil, errors.New("pubsub: nats connection required")
	}
	if strings.ContainsAny(opts.Prefix, "*>") {
		return nil, fmt.Errorf("pubsub: nats prefix %q holds a wildcard (* >)", opts.Prefix)
	}
	b := &NATSBroker{
		local:  NewInProcessBroker(),
		conn:   opts.Conn,
		prefix: opts.Prefix + ".",
		closed: make(chan struct{}),
	}
	var err error
	// Subscribe refuses an empty prefix, and one with a space or an empty part.
	if b.sub, err = b.conn.Subscribe(b.prefix+">", b.receive); err != nil {
		return nil, fmt.Errorf("pubsub: nats subscribe %s>: %w", b.prefix, err)
	}
	err = b.Ping(ctx)
	if err == nil {
		err = b.refused()
	}
	if err != nil {
		_ = b.sub.Unsubscribe()
		return nil, err
	}
	connected.Set(1)

	context.AfterFunc(ctx, func() { _ = b.Close() })
	go watch(ctx, b.closed, cmp.Or(opts.PingInterval, defaultPingInterval), "nats", b.Ping)
	return b, nil
}

// refused says whether the server has refused the subscription. The client keeps
// that as the last error of the connection only, and the broker would hear nothing.
func (b *NATSBroker) refused() error {
	err := b.conn.LastError()
	if errors.Is(err, nats.ErrPermissionViolation) && strings.Contains(err.Error(), `"`+b.sub.Subject+`"`) {
		return fmt.Errorf("pubsub: %w", err)
	}
	return nil
}

// maxSubject keeps a subject well below the 4096 bytes of a protocol line. The
// server cuts the connection of a client that sends more, and Publish would not
// report it.
const maxSubject = 2048

// subject puts topic in one token that topicOf can read back, so two topics
// never share a subject. A dot would start another token.
func (b *NATSBroker) subject(topic string) string {
	return b.prefix + strings.ReplaceAll(url.QueryEscape(topic), ".", "%2E")
}

func (b *NATSBroker) topicOf(subject string) (string, error) {
	return url.QueryUnescape(strings.TrimPrefix(subject, b.prefix))
}

// receive hands a message to the local subscribers of its topic.
func (b *NATSBroker) receive(message *nats.Msg) {
	topic, err := b.topicOf(message.Subject)
	if err != nil {
		return // not from a broker
	}
	received.WithLabelValues(topic).Inc()
	b.local.deliver(topic, message.Data)
}

// Ping checks that NATS answers, for a readiness probe.
func (b *NATSBroker) Ping(ctx context.Context) error {
	if err := natsx.Ping(ctx, b.conn); err != nil {
		return fmt.Errorf("pubsub: %w", err)
	}
	return nil
}

// Publish sends payload to the topic's subject. The payload reaches local
// subscribers through the subscription, like any peer's. While the connection is
// lost the client keeps payloads and sends them when it is back, up to its
// buffer; after that Publish fails.
func (b *NATSBroker) Publish(ctx context.Context, topic string, payload []byte) error {
	select {
	case <-b.closed:
		return errors.New("pubsub: broker closed")
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	subject := b.subject(topic)
	if topic == "" || len(subject) > maxSubject {
		return fmt.Errorf("pubsub: nats topic is empty or too long (subject of %d bytes, at most %d)", len(subject), maxSubject)
	}
	if err := b.conn.Publish(subject, payload); err != nil {
		return fmt.Errorf("pubsub: nats publish %s: %w", topic, err)
	}
	published.WithLabelValues(topic).Inc()
	return nil
}

// Subscribe delegates to the in-process broker, which receives every payload
// that arrives on the subscription.
func (b *NATSBroker) Subscribe(ctx context.Context, topic string) (<-chan []byte, error) {
	return b.local.Subscribe(ctx, topic)
}

// Close unsubscribes and closes every local subscriber channel. The connection
// stays open. Safe to call more than once.
func (b *NATSBroker) Close() error {
	var err error
	b.once.Do(func() {
		close(b.closed)
		connected.Set(0)
		err = b.sub.Unsubscribe()
		_ = b.local.Close()
	})
	return err
}
