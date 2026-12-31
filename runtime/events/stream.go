package events

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// StreamConfig describes the stream of the events of a product.
type StreamConfig struct {
	Product    string        // required
	Name       string        // "" is upper(Product) + "_EVENTS"
	MaxAge     time.Duration // how long the stream keeps an event; 0 is 7 days
	Replicas   int           // 0 is 1; 3 on a cluster
	Duplicates time.Duration // how long a message id is remembered; 0 is 2 minutes
}

func (c StreamConfig) name() string {
	return cmp.Or(c.Name, strings.ToUpper(c.Product)+"_EVENTS")
}

func (c StreamConfig) subject() string { return c.Product + ".>" }

func (c StreamConfig) check() error {
	if !ValidProduct(c.Product) {
		return fmt.Errorf("events: product %q is not 2 to 16 lower-case letters and digits", c.Product)
	}
	return nil
}

// EnsureStream creates the stream, or changes it to c: limits retention on disk, the
// oldest events go first.
func EnsureStream(ctx context.Context, js jetstream.JetStream, c StreamConfig) error {
	if err := c.check(); err != nil {
		return err
	}
	_, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:       c.name(),
		Subjects:   []string{c.subject()},
		Retention:  jetstream.LimitsPolicy,
		Storage:    jetstream.FileStorage,
		Discard:    jetstream.DiscardOld,
		MaxAge:     cmp.Or(c.MaxAge, 7*24*time.Hour),
		Replicas:   cmp.Or(c.Replicas, 1),
		Duplicates: cmp.Or(c.Duplicates, 2*time.Minute),
	})
	if err != nil {
		return fmt.Errorf("events: stream %s: %w", c.name(), withLastError(js, err))
	}
	return nil
}

// CheckStream only reads the stream: it fails unless the stream exists and takes the
// subjects of the product. It is for a service that may not manage streams.
func CheckStream(ctx context.Context, js jetstream.JetStream, c StreamConfig) error {
	if err := c.check(); err != nil {
		return err
	}
	stream, err := js.Stream(ctx, c.name())
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return fmt.Errorf("events: stream %s does not exist: create it, or let the service do so", c.name())
	}
	if err != nil {
		return fmt.Errorf("events: stream %s: %w", c.name(), withLastError(js, err))
	}
	subjects := stream.CachedInfo().Config.Subjects
	if !slices.ContainsFunc(subjects, func(p string) bool { return covers(p, c.subject()) }) {
		return fmt.Errorf("events: stream %s does not take %s: its subjects are %v", c.name(), c.subject(), subjects)
	}
	return nil
}

// covers reports whether the subject pattern matches every subject that subject
// matches: "*" is one token, ">" one or more.
func covers(pattern, subject string) bool {
	p, s := strings.Split(pattern, "."), strings.Split(subject, ".")
	for i, token := range p {
		switch {
		case token == ">":
			return len(s) > i
		case i >= len(s):
			return false
		case token == "*" && s[i] != ">":
		case token != s[i]:
			return false
		}
	}
	return len(p) == len(s)
}

// withLastError adds the last error of the connection: a right that the user lacks
// shows up there, while the request itself only times out.
func withLastError(js jetstream.JetStream, err error) error {
	if last := js.Conn().LastError(); last != nil {
		return errors.Join(err, last)
	}
	return err
}
