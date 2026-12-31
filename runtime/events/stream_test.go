package events

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/appsome/ix/runtime/natsx/natstest"
)

// connect starts a server, unless one is given, and returns JetStream on it.
func connect(t *testing.T, s ...*server.Server) jetstream.JetStream {
	t.Helper()
	if len(s) == 0 {
		s = append(s, natstest.RunServer(t))
	}
	nc, err := nats.Connect(s[0].ClientURL(), nats.MaxReconnects(-1), nats.ReconnectWait(50*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	return js
}

func TestEnsureStream(t *testing.T) {
	ctx := context.Background()
	js := connect(t)
	c := StreamConfig{Product: "billing"}
	for range 2 {
		if err := EnsureStream(ctx, js, c); err != nil {
			t.Fatal(err)
		}
	}
	s, err := js.Stream(ctx, "BILLING_EVENTS")
	if err != nil {
		t.Fatal(err)
	}
	got := s.CachedInfo().Config
	if got.Subjects[0] != "billing.>" || got.MaxAge != 7*24*time.Hour || got.Duplicates != 2*time.Minute || got.Retention != jetstream.LimitsPolicy {
		t.Errorf("config %+v", got)
	}

	c.MaxAge, c.Name = time.Hour, ""
	if err := EnsureStream(ctx, js, c); err != nil {
		t.Fatal(err)
	}
	if info, _ := s.Info(ctx); info.Config.MaxAge != time.Hour {
		t.Errorf("MaxAge %v after the change", info.Config.MaxAge)
	}
	if err := EnsureStream(ctx, js, StreamConfig{Product: "Billing"}); err == nil {
		t.Error("a bad product is accepted")
	}
}

func TestCheckStream(t *testing.T) {
	ctx := context.Background()
	js := connect(t)
	c := StreamConfig{Product: "billing", Name: "EVENTS"}
	if err := CheckStream(ctx, js, c); err == nil || !strings.Contains(err.Error(), "EVENTS does not exist") {
		t.Errorf("missing stream: %v", err)
	}
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "EVENTS", Subjects: []string{"billing.invoice.>"}}); err != nil {
		t.Fatal(err)
	}
	if err := CheckStream(ctx, js, c); err == nil || !strings.Contains(err.Error(), "does not take billing.>") {
		t.Errorf("narrow stream: %v", err)
	}
	if _, err := js.UpdateStream(ctx, jetstream.StreamConfig{Name: "EVENTS", Subjects: []string{"billing.>", "other.>"}}); err != nil {
		t.Fatal(err)
	}
	if err := CheckStream(ctx, js, c); err != nil {
		t.Errorf("wide stream: %v", err)
	}
}

func TestCovers(t *testing.T) {
	for _, tc := range []struct {
		pattern, subject string
		want             bool
	}{
		{"billing.>", "billing.>", true},
		{">", "billing.>", true},
		{"*.>", "billing.>", true},
		{"billing.*", "billing.>", false},
		{"billing.invoice.>", "billing.>", false},
		{"other.>", "billing.>", false},
		{"billing", "billing.>", false},
		{"billing.*.*", "billing.a.b", true},
		{"billing.*", "billing.a.b", false},
	} {
		if got := covers(tc.pattern, tc.subject); got != tc.want {
			t.Errorf("covers(%q, %q) = %v", tc.pattern, tc.subject, got)
		}
	}
}
