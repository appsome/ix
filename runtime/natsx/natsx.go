// Package natsx opens NATS connections the way ix services need them: a failure
// at start is an error, and a connection lost later is retried forever.
package natsx

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

// timeout limits the first connection to each server, Ping and Close.
const timeout = 5 * time.Second

// Config says how to reach and log in to NATS. Only URL is required.
type Config struct {
	// URL is nats://host:4222, or tls:// for TLS; several are separated by commas.
	URL string
	// Name is what the server's monitoring calls the connection. "" uses the name
	// of the binary.
	Name string
	// CredsFile holds the user JWT and seed ("nsc generate creds").
	CredsFile string
	// NKeySeedFile holds the seed of an NKey user.
	NKeySeedFile string
	// TLSCA is a PEM file with the CA of the server, when the system does not know
	// it. TLSCert and TLSKey are the client certificate.
	TLSCA, TLSCert, TLSKey string
}

// ConfigFromEnv reads NATS_URL, NATS_NAME, NATS_CREDS, NATS_NKEY_SEED_FILE,
// NATS_TLS_CA, NATS_TLS_CERT and NATS_TLS_KEY.
func ConfigFromEnv() Config {
	return Config{
		URL:          os.Getenv("NATS_URL"),
		Name:         os.Getenv("NATS_NAME"),
		CredsFile:    os.Getenv("NATS_CREDS"),
		NKeySeedFile: os.Getenv("NATS_NKEY_SEED_FILE"),
		TLSCA:        os.Getenv("NATS_TLS_CA"),
		TLSCert:      os.Getenv("NATS_TLS_CERT"),
		TLSKey:       os.Getenv("NATS_TLS_KEY"),
	}
}

// Connect opens a connection and fails when no server answers within 5 seconds
// each, or sooner by the deadline of ctx. Once connected it reconnects forever;
// losing and regaining the server is logged (NATS001, NATS002). ctx is for this
// call only: end the connection with Close.
func Connect(ctx context.Context, cfg Config) (*nats.Conn, error) {
	if cfg.URL == "" {
		return nil, errors.New("natsx: no URL")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("natsx: %w", err)
	}
	wait := timeout
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline))
	}

	opts := []nats.Option{
		nats.Name(cmp.Or(cfg.Name, filepath.Base(os.Args[0]))),
		nats.Timeout(wait),
		nats.DrainTimeout(timeout),
		nats.MaxReconnects(-1),
		// Without this the client closes for good when the login fails twice, as it
		// does while credentials are being replaced.
		nats.IgnoreAuthErrorAbort(),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			if err != nil { // nil: closed on purpose
				log.Printf("NATS001: connection lost: %v", err)
			}
		}),
		nats.ReconnectHandler(func(nc *nats.Conn) {
			log.Printf("NATS002: connected again to %s", nc.ConnectedUrlRedacted())
		}),
	}
	if cfg.CredsFile != "" {
		opts = append(opts, nats.UserCredentials(cfg.CredsFile))
	}
	if cfg.NKeySeedFile != "" {
		nkey, err := nats.NkeyOptionFromSeed(cfg.NKeySeedFile)
		if err != nil {
			return nil, fmt.Errorf("natsx: seed file: %w", err)
		}
		opts = append(opts, nkey)
	}
	if cfg.TLSCA != "" {
		opts = append(opts, nats.RootCAs(cfg.TLSCA))
	}
	if cfg.TLSCert != "" || cfg.TLSKey != "" {
		opts = append(opts, nats.ClientCert(cfg.TLSCert, cfg.TLSKey))
	}

	nc, err := nats.Connect(cfg.URL, opts...)
	if err != nil {
		// The URL may hold a password, and a url.Error quotes it.
		var bad *url.Error
		if errors.As(err, &bad) {
			return nil, fmt.Errorf("natsx: bad URL: %w", bad.Err)
		}
		return nil, fmt.Errorf("natsx: connect to %s: %w", servers(cfg.URL), err)
	}
	return nc, nil
}

// servers is a URL of Config without its users and passwords.
func servers(urls string) string {
	list := strings.Split(urls, ",")
	for i, u := range list {
		list[i] = u[strings.LastIndex(u, "@")+1:]
	}
	return strings.Join(list, ",")
}

// Ping checks that the server answers, for a readiness probe. It waits 5
// seconds, or less by the deadline of ctx.
func Ping(ctx context.Context, nc *nats.Conn) error {
	if status := nc.Status(); status != nats.CONNECTED {
		return fmt.Errorf("natsx: ping: connection is %s", status)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := nc.FlushWithContext(ctx); err != nil {
		return fmt.Errorf("natsx: ping: %w", err)
	}
	return nil
}

// Close lets the subscribers finish what has arrived, sends what was published
// and closes nc. It returns when that is done; for a connection from Connect that
// is within 10 seconds.
func Close(nc *nats.Conn) {
	if nc.Drain() != nil {
		return // closed already, or just now because the server is away
	}
	for !nc.IsClosed() {
		time.Sleep(5 * time.Millisecond)
	}
}

// MaxSubject keeps a subject well below the 4096 bytes of a protocol line. The
// server cuts the connection of a client that sends more, and a publish on core
// NATS would not report it.
const MaxSubject = 2048

// Token writes any text as one token of a subject, or as the name of a consumer.
// Two texts never give the same token, and ParseToken reads it back.
func Token(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), ".", "%2E") // a dot starts another token
}

// ParseToken reads what Token wrote.
func ParseToken(token string) (string, error) { return url.QueryUnescape(token) }
