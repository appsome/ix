package natsx

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/appsome/ix/runtime/natsx/natstest"
)

func TestConfigFromEnv(t *testing.T) {
	want := Config{URL: "url", Name: "name", CredsFile: "creds", NKeySeedFile: "seed", TLSCA: "ca", TLSCert: "cert", TLSKey: "key"}
	for name, value := range map[string]string{
		"NATS_URL": "url", "NATS_NAME": "name", "NATS_CREDS": "creds", "NATS_NKEY_SEED_FILE": "seed",
		"NATS_TLS_CA": "ca", "NATS_TLS_CERT": "cert", "NATS_TLS_KEY": "key",
	} {
		t.Setenv(name, value)
	}
	if got := ConfigFromEnv(); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestConnect(t *testing.T) {
	nc, err := Connect(context.Background(), Config{URL: natstest.RunServer(t).ClientURL(), Name: "widgets"})
	if err != nil {
		t.Fatal(err)
	}
	if nc.Opts.Name != "widgets" {
		t.Errorf("name = %q", nc.Opts.Name)
	}
	// The client gives up after two minutes, or two refused logins, by default.
	if nc.Opts.MaxReconnect != -1 || !nc.Opts.IgnoreAuthErrorAbort {
		t.Errorf("reconnects %d times, ignores refused logins: %v; want forever", nc.Opts.MaxReconnect, nc.Opts.IgnoreAuthErrorAbort)
	}
	if err := Ping(context.Background(), nc); err != nil {
		t.Error(err)
	}
	Close(nc)
	if !nc.IsClosed() {
		t.Error("open after Close")
	}
	Close(nc) // a second time is harmless
}

func TestConnectWithAnNKey(t *testing.T) {
	seedFile := func() (path, public string) {
		user, err := nkeys.CreateUser()
		if err != nil {
			t.Fatal(err)
		}
		seed, _ := user.Seed()
		public, _ = user.PublicKey()
		path = filepath.Join(t.TempDir(), "seed")
		if err := os.WriteFile(path, seed, 0o600); err != nil {
			t.Fatal(err)
		}
		return path, public
	}
	known, public := seedFile()
	stranger, _ := seedFile()
	url := natstest.RunServer(t, func(o *server.Options) { o.Nkeys = []*server.NkeyUser{{Nkey: public}} }).ClientURL()

	nc, err := Connect(context.Background(), Config{URL: url, NKeySeedFile: known})
	if err != nil {
		t.Fatal(err)
	}
	Close(nc)
	if nc, err := Connect(context.Background(), Config{URL: url, NKeySeedFile: stranger}); err == nil {
		nc.Close()
		t.Error("connected with the seed of a stranger")
	}
}

func TestServerHasJetStream(t *testing.T) {
	nc, err := Connect(context.Background(), Config{URL: natstest.RunServer(t).ClientURL()})
	if err != nil {
		t.Fatal(err)
	}
	defer Close(nc)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: "test"}); err != nil {
		t.Fatal(err)
	}
}

// Close loses neither what was published nor what a subscriber is working on.
func TestCloseFinishes(t *testing.T) {
	s := natstest.RunServer(t)
	nc, err := Connect(context.Background(), Config{URL: s.ClientURL()})
	if err != nil {
		t.Fatal(err)
	}
	handled := 0
	if _, err := nc.Subscribe("work", func(*nats.Msg) {
		time.Sleep(10 * time.Millisecond)
		handled++
	}); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if err := nc.Publish("work", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := Ping(context.Background(), nc); err != nil {
		t.Fatal(err)
	}
	Close(nc)
	if handled != 10 {
		t.Errorf("handled %d of 10", handled)
	}
}

func TestServerAway(t *testing.T) {
	s := natstest.RunServer(t)
	nc, err := Connect(context.Background(), Config{URL: s.ClientURL()})
	if err != nil {
		t.Fatal(err)
	}
	s.Shutdown()
	s.WaitForShutdown()

	for nc.IsConnected() {
		time.Sleep(time.Millisecond)
	}

	start := time.Now()
	if Ping(context.Background(), nc) == nil {
		t.Error("Ping succeeds without a server")
	}
	if _, err := Connect(context.Background(), Config{URL: s.ClientURL()}); err == nil {
		t.Error("connected to a server that is away")
	}
	Close(nc)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %s", d)
	}
}

func TestConnectRefuses(t *testing.T) {
	url := natstest.RunServer(t).ClientURL()
	missing := filepath.Join(t.TempDir(), "missing")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx  context.Context
		cfg  Config
		want string
	}{
		"no URL":       {t.Context(), Config{}, "no URL"},
		"bad URL":      {t.Context(), Config{URL: "nats://u:s3cret word@127.0.0.1:1"}, "bad URL"},
		"nobody there": {t.Context(), Config{URL: "nats://u:s3cret@127.0.0.1:1,127.0.0.1:2"}, "127.0.0.1:1,127.0.0.1:2"},
		"canceled":     {canceled, Config{URL: url}, "canceled"},
		"credentials":  {t.Context(), Config{URL: url, CredsFile: missing}, missing},
		"seed":         {t.Context(), Config{URL: url, NKeySeedFile: missing}, missing},
		"CA":           {t.Context(), Config{URL: url, TLSCA: missing}, missing},
		"certificate":  {t.Context(), Config{URL: url, TLSCert: missing}, "certificate"},
		"key, no cert": {t.Context(), Config{URL: url, TLSKey: missing}, "certificate"},
	} {
		nc, err := Connect(tc.ctx, tc.cfg)
		if err == nil {
			nc.Close()
			t.Errorf("%s: connected", name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
