package events

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/appsome/ix/runtime/auth"
)

const org = "0193b2c4-1f2e-7c3d-8a4b-5c6d7e8f9a0b"

func connected() Event {
	return Event{
		ID:          "01937f5e-8c2a-7d43-9b1e-4f0a6c2d9e10",
		Type:        "station.connected",
		OrgID:       org,
		Subject:     URN("cpms", org, "station", "k7f2.CP001"),
		Actor:       "station:k7f2.CP001",
		Traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		Time:        time.Date(2026, 11, 26, 11, 15, 3, 120_000_000, time.FixedZone("CET", 3600)),
		Data:        json.RawMessage(`{"station_key":"k7f2.CP001","station_id":"CP001"}`),
	}
}

func TestEnvelopeFixture(t *testing.T) {
	want, err := os.ReadFile("testdata/envelope.json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(Envelope("cpms", connected()))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, bytes.TrimSpace(want)) {
		t.Errorf("envelope\n got %s\nwant %s", got, want)
	}
}

func TestEnvelopeLeavesOutWhatIsEmpty(t *testing.T) {
	e := connected()
	e.Subject, e.Actor, e.Traceparent = "", "", ""
	body, _ := json.Marshal(Envelope("billing", e))
	var attrs map[string]json.RawMessage
	if err := json.Unmarshal(body, &attrs); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range attrs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"data", "datacontenttype", "id", "orgid", "source", "specversion", "time", "type"}; !slices.Equal(keys, want) {
		t.Errorf("keys %v, want %v", keys, want)
	}
	if string(attrs["source"]) != `"urn:billing"` || string(attrs["type"]) != `"billing.station.connected"` {
		t.Errorf("source %s, type %s", attrs["source"], attrs["type"])
	}
}

func TestValidate(t *testing.T) {
	for name, change := range map[string]func(*Event){
		"no id":          func(e *Event) { e.ID = "" },
		"id not a uuid":  func(e *Event) { e.ID = "42" },
		"type upper":     func(e *Event) { e.Type = "Station.connected" },
		"type empty":     func(e *Event) { e.Type = "" },
		"type with dash": func(e *Event) { e.Type = "station-connected" },
		"type dot end":   func(e *Event) { e.Type = "station." },
		"no org":         func(e *Event) { e.OrgID = "" },
		"org with dot":   func(e *Event) { e.OrgID = "a.b" },
		"org wildcard":   func(e *Event) { e.OrgID = "*" },
		"org too long":   func(e *Event) { e.OrgID = strings.Repeat("a", 65) },
		"bad subject":    func(e *Event) { e.Subject = "station/1" },
		"no time":        func(e *Event) { e.Time = time.Time{} },
		"data array":     func(e *Event) { e.Data = json.RawMessage(`[1]`) },
		"data null":      func(e *Event) { e.Data = json.RawMessage(`null`) },
		"data none":      func(e *Event) { e.Data = nil },
		"data too big":   func(e *Event) { e.Data = json.RawMessage(`{"a":"` + strings.Repeat("x", MaxData) + `"}`) },
	} {
		e := connected()
		change(&e)
		if err := e.Validate(); err == nil {
			t.Errorf("%s: valid", name)
		}
	}
	for name, change := range map[string]func(*Event){
		"as it is":     func(*Event) {},
		"one word":     func(e *Event) { e.Type = "ping" },
		"digits":       func(e *Event) { e.Type = "v2.order_paid" },
		"no subject":   func(e *Event) { e.Subject = "" },
		"org not uuid": func(e *Event) { e.OrgID = "org_1" },
		"empty object": func(e *Event) { e.Data = json.RawMessage(`{}`) },
		"largest data": func(e *Event) { e.Data = json.RawMessage(`{"a":"` + strings.Repeat("x", MaxData-8) + `"}`) },
	} {
		e := connected()
		change(&e)
		if err := e.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestNATSSubject(t *testing.T) {
	e := connected()
	e.Type = "session.started"
	if got := NATSSubject("billing", e); got != "billing.session.started."+org {
		t.Errorf("subject %q", got)
	}
}

func TestURN(t *testing.T) {
	u := URN("billing", org, "invoice", "2026/7:a")
	product, orgID, typ, id, err := ParseURN(u)
	if err != nil || product != "billing" || orgID != org || typ != "invoice" || id != "2026/7:a" {
		t.Errorf("ParseURN(%q) = %q %q %q %q %v", u, product, orgID, typ, id, err)
	}
	for _, bad := range []string{
		"", "urn:", "billing:" + org + ":invoice/1", "urn:billing:" + org,
		"urn:billing:" + org + ":invoice", "urn:billing:" + org + ":/1", "urn:billing:" + org + ":invoice/",
		"urn:Billing:" + org + ":invoice/1", "urn:b:" + org + ":invoice/1", "urn:billing:a.b:invoice/1",
	} {
		if _, _, _, _, err := ParseURN(bad); err == nil {
			t.Errorf("ParseURN(%q) has no error", bad)
		}
	}
}

func TestValidProduct(t *testing.T) {
	for s, want := range map[string]bool{
		"billing": true, "ab": true, "app2": true, strings.Repeat("a", 16): true,
		"a": false, "2app": false, "Billing": false, "bill_ing": false, "bill.ing": false, strings.Repeat("a", 17): false,
	} {
		if ValidProduct(s) != want {
			t.Errorf("ValidProduct(%q) != %v", s, want)
		}
	}
}

func TestNewEvent(t *testing.T) {
	principal := auth.WithPrincipal(context.Background(), &auth.Principal{Subject: "user:ada", Actor: "user:support"})
	ctx := WithTraceparent(principal, "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	before := time.Now()
	e, err := NewEvent(ctx, "order.paid", org, map[string]int{"cents": 1200})
	if err != nil {
		t.Fatal(err)
	}
	if id, err := uuid.Parse(e.ID); err != nil || id.Version() != 7 {
		t.Errorf("id %q is not a UUIDv7", e.ID)
	}
	if e.Actor != "user:support" || e.Traceparent != TraceparentFrom(ctx) || string(e.Data) != `{"cents":1200}` {
		t.Errorf("event %+v", e)
	}
	// No part of a microsecond: a timestamptz would round it, and the row would differ.
	if e.Time.Location() != time.UTC || e.Time.Before(before.Add(-time.Second)) || e.Time.Nanosecond()%1000 != 0 {
		t.Errorf("time %v", e.Time)
	}

	e, _ = NewEvent(WithActor(principal, "svc:importer"), "order.paid", org, struct{}{})
	if e.Actor != "svc:importer" {
		t.Errorf("WithActor lost to the principal: %q", e.Actor)
	}
	e, _ = NewEvent(context.Background(), "order.paid", org, struct{}{})
	if e.Actor != "" || e.Traceparent != "" {
		t.Errorf("actor %q, traceparent %q without either", e.Actor, e.Traceparent)
	}

	if _, err := NewEvent(ctx, "order.paid", org, []int{1}); err == nil {
		t.Error("data that is not an object is accepted")
	}
	if _, err := NewEvent(ctx, "order.paid", org, func() {}); err == nil {
		t.Error("data that is not JSON is accepted")
	}
	if _, err := NewEvent(ctx, "order.paid", "", struct{}{}); err == nil {
		t.Error("an event without an org is accepted")
	}
}
