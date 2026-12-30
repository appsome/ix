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
	// Config says how to reach NATS, for example natsx.ConfigFromEnv(). Its URL is
	// required.
	Config natsx.Config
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
	prefix string // with the dot

	closed chan struct{}
	once   sync.Once
}

// NewNATSBroker connects, subscribes to every subject under opts.Prefix and
// returns once the server has accepted the subscription. The broker runs until ctx
// is cancelled or Close is called.
func NewNATSBroker(ctx context.Context, opts NATSOptions) (*NATSBroker, error) {
	if strings.ContainsAny(opts.Prefix, "*>") {
		return nil, fmt.Errorf("pubsub: nats prefix %q holds a wildcard (* >)", opts.Prefix)
	}
	conn, err := natsx.Connect(ctx, opts.Config)
	if err != nil {
		return nil, fmt.Errorf("pubsub: %w", err)
	}
	b := &NATSBroker{
		local:  NewInProcessBroker(),
		conn:   conn,
		prefix: opts.Prefix + ".",
		closed: make(chan struct{}),
	}
	if err := b.listen(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	connected.Set(1)

	context.AfterFunc(ctx, func() { _ = b.Close() })
	go watch(ctx, b.closed, cmp.Or(opts.PingInterval, defaultPingInterval), "nats", b.Ping)
	return b, nil
}

// listen subscribes and returns once the server has answered.
func (b *NATSBroker) listen(ctx context.Context) error {
	// Subscribe refuses an empty prefix, and one with a space or an empty part.
	if _, err := b.conn.Subscribe(b.prefix+">", b.receive); err != nil {
		return fmt.Errorf("pubsub: nats subscribe %s>: %w", b.prefix, err)
	}
	if err := b.Ping(ctx); err != nil {
		return err
	}
	// The client keeps a refused subscription as the last error of the connection
	// only, and the broker would hear nothing.
	if err := b.conn.LastError(); errors.Is(err, nats.ErrPermissionViolation) {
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
	count(received, topic)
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
	count(published, topic)
	return nil
}

// Subscribe delegates to the in-process broker, which receives every payload
// that arrives on the subscription.
func (b *NATSBroker) Subscribe(ctx context.Context, topic string) (<-chan []byte, error) {
	return b.local.Subscribe(ctx, topic)
}

// Close sends what was published, closes the connection and every local
// subscriber channel. Safe to call more than once.
func (b *NATSBroker) Close() error {
	b.once.Do(func() {
		close(b.closed)
		connected.Set(0)
		natsx.Close(b.conn)
		_ = b.local.Close()
	})
	return nil
}
