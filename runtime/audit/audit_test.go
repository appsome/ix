package audit

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/appsome/ix/runtime/auth"
)

const org = "0b8f3c1e-5d2a-4f6b-9c7d-1e2f3a4b5c6d"

func TestFillTakesWhatIsMissingFromTheRequest(t *testing.T) {
	user := auth.WithPrincipal(context.Background(), &auth.Principal{Subject: "user:42", OrgID: org})
	user = WithRequest(user, RequestInfo{IP: "203.0.113.7", RequestID: "r1"})
	e := Entry{Action: "invoice.void", EntityType: "invoice", EntityID: "7"}
	before := time.Now().UTC().Truncate(time.Microsecond)
	if err := e.Fill(user); err != nil {
		t.Fatal(err)
	}
	if e.Actor != "user:42" || e.OnBehalfOf != "" || e.OrgID != org || e.Outcome != OutcomeOK ||
		e.Request.IP != "203.0.113.7" || e.Request.RequestID != "r1" || len(e.ID) != 36 || e.Changes == nil {
		t.Fatalf("%+v", e)
	}
	if e.At.Before(before) || e.At.Location() != time.UTC || e.At.Nanosecond()%1000 != 0 {
		t.Fatalf("at %v", e.At)
	}

	// Somebody who acts for a user: the actor did it, on behalf of the user.
	support := auth.WithPrincipal(context.Background(), &auth.Principal{Subject: "user:42", Actor: "user:support-1", OrgID: org})
	e = Entry{Action: "invoice.void"}
	if err := e.Fill(support); err != nil || e.Actor != "user:support-1" || e.OnBehalfOf != "user:42" {
		t.Fatalf("%+v, %v", e, err)
	}

	// Also when the entry names the actor of the principal itself.
	e = Entry{Action: "invoice.void", Actor: "user:support-1"}
	if err := e.Fill(support); err != nil || e.OnBehalfOf != "user:42" {
		t.Fatalf("%+v, %v", e, err)
	}
	// The user who acts for nobody acted for nobody.
	e = Entry{Action: "invoice.void", Actor: "user:42"}
	if err := e.Fill(support); err != nil || e.OnBehalfOf != "" {
		t.Fatalf("%+v, %v", e, err)
	}

	// For whom it was done can be said by the entry.
	e = Entry{Action: "invoice.void", OnBehalfOf: "user:7"}
	if err := e.Fill(support); err != nil || e.Actor != "user:support-1" || e.OnBehalfOf != "user:7" {
		t.Fatalf("%+v, %v", e, err)
	}

	// What the entry says itself wins.
	at := time.Date(2026, 3, 4, 5, 6, 7, 123456789, time.FixedZone("x", 3600))
	e = Entry{
		ID: strings.ToUpper(org), At: at, OrgID: "", Actor: "svc:billing-job", Action: "invoice.void",
		Outcome: OutcomeDenied, Request: RequestInfo{IP: "198.51.100.1"}, Changes: map[string]any{"a": 1},
	}
	if err := e.Fill(support); err != nil {
		t.Fatal(err)
	}
	if e.ID != org || e.Actor != "svc:billing-job" || e.OnBehalfOf != "" || e.Outcome != OutcomeDenied || e.Request.IP != "198.51.100.1" ||
		e.Request.RequestID != "" || !e.At.Equal(at.Truncate(time.Microsecond)) || e.At.Location() != time.UTC {
		t.Fatalf("%+v", e)
	}
	// An org is taken from the principal only when the entry has none.
	if e.OrgID != org {
		t.Fatalf("org %q", e.OrgID)
	}
	e = Entry{Action: "invoice.void", OrgID: "11111111-2222-4333-8444-555555555555"}
	if err := e.Fill(support); err != nil || e.OrgID != "11111111-2222-4333-8444-555555555555" {
		t.Fatalf("%+v, %v", e, err)
	}
}

func TestFillRefusesAnEntryThatSaysTooLittleOrTooMuch(t *testing.T) {
	user := auth.WithPrincipal(context.Background(), &auth.Principal{Subject: "user:42"})
	e := Entry{Action: "invoice.void"}
	if err := e.Fill(context.Background()); !errors.Is(err, ErrNoActor) {
		t.Fatalf("no actor: %v", err)
	}
	for name, e := range map[string]Entry{
		"no action":                    {},
		"an action without an area":    {Action: "void"},
		"an action in capitals":        {Action: "Invoice.Void"},
		"an action with a space":       {Action: "invoice.void now"},
		"an action that ends in a dot": {Action: "invoice."},
		"an id that is no UUID":        {Action: "invoice.void", ID: "7"},
		"an unknown outcome":           {Action: "invoice.void", Outcome: "maybe"},
		"changes that are no JSON":     {Action: "invoice.void", Changes: map[string]any{"f": func() {}}},
		"changes that are too large":   {Action: "invoice.void", Changes: map[string]any{"x": strings.Repeat("a", MaxChangesBytes)}},
	} {
		if err := e.Fill(user); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, action := range []string{"invoice.void", "authz.policy_add", "a1.b_2.c"} {
		e := Entry{Action: action, Changes: map[string]any{"x": strings.Repeat("a", MaxChangesBytes-8)}}
		if err := e.Fill(user); err != nil {
			t.Errorf("%s: %v", action, err)
		}
	}
}

// What the database refuses is cleaned: a NUL, bytes that are no UTF-8, a text too
// long for an index.
func TestFillCleansTheText(t *testing.T) {
	e := Entry{
		Actor: strings.Repeat("a", 3000), OnBehalfOf: "user:\x00", Action: "invoice.void", EntityType: "in\xffvoice", EntityID: "7\x00",
		Changes: map[string]any{"k\x00": "v\x00", "list": []any{"\x00"}, "escaped": `\u0000`, "n": 12345678901234567},
		Request: RequestInfo{UserAgent: strings.Repeat("u", 300), RequestID: "r\x00", TraceID: strings.Repeat("t", 100)},
	}
	if err := e.Fill(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.Actor != strings.Repeat("a", 256) || e.OnBehalfOf != "user:\uFFFD" || e.EntityType != "in\uFFFDvoice" || e.EntityID != "7\uFFFD" {
		t.Fatalf("%+v", e)
	}
	if len(e.Request.UserAgent) != maxUserAgent || e.Request.RequestID != "r\uFFFD" || len(e.Request.TraceID) != maxRequestID {
		t.Fatalf("%+v", e.Request)
	}
	raw, _ := json.Marshal(e.Changes)
	if want := "{\"escaped\":\"\\\\u0000\",\"k\uFFFD\":\"v\uFFFD\",\"list\":[\"\uFFFD\"],\"n\":12345678901234567}"; string(raw) != want {
		t.Fatalf("changes %s, want %s", raw, want)
	}
	// Changes without a NUL stay as they were given.
	changes := map[string]any{"n": 1}
	e = Entry{Actor: "svc:x", Action: "invoice.void", Changes: changes}
	if err := e.Fill(context.Background()); err != nil || !reflect.DeepEqual(e.Changes, changes) {
		t.Fatalf("%+v, %v", e.Changes, err)
	}
}

func TestRedact(t *testing.T) {
	in := map[string]any{
		"name":     "a",
		"password": "hunter2",
		"nested":   map[string]any{"token": "t", "keep": 1},
		"list":     []any{map[string]any{"token": "t2"}, "x"},
		"diff":     map[string]any{"from": "old", "to": "new"},
	}
	got := Redact(in, "password", "token")
	want := map[string]any{
		"name":     "a",
		"password": Redacted,
		"nested":   map[string]any{"token": Redacted, "keep": json.Number("1")},
		"list":     []any{map[string]any{"token": Redacted}, "x"},
		"diff":     map[string]any{"from": "old", "to": "new"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if in["password"] != "hunter2" || in["nested"].(map[string]any)["token"] != "t" {
		t.Fatalf("Redact changed what it was given: %v", in)
	}
	// Also inside values of other types.
	type creds struct {
		Token string `json:"token"`
		User  string `json:"user"`
	}
	got = Redact(map[string]any{
		"headers": map[string]string{"token": "s1", "accept": "json"},
		"items":   []map[string]any{{"password": "s2"}},
		"creds":   creds{Token: "s3", User: "ada"},
		"ptr":     &creds{Token: "s4"},
	}, "password", "token")
	raw, _ := json.Marshal(got)
	if want := `{"creds":{"token":"[redacted]","user":"ada"},"headers":{"accept":"json","token":"[redacted]"},"items":[{"password":"[redacted]"}],"ptr":{"token":"[redacted]","user":""}}`; string(raw) != want {
		t.Fatalf("got %s", raw)
	}
	// What is no JSON is redacted as far as it can be walked; Fill refuses it.
	if got := Redact(map[string]any{"token": "s", "f": func() {}}, "token"); got["token"] != Redacted {
		t.Fatalf("got %v", got)
	}
	if got := Redact(nil, "token"); got == nil || len(got) != 0 {
		t.Fatalf("got %v", got)
	}
	// The whole of a changed secret goes, both sides of it.
	if got := Redact(Diff(map[string]any{"password": "a"}, map[string]any{"password": "b"}), "password"); got["password"] != Redacted {
		t.Fatalf("got %v", got)
	}
}

func TestDiff(t *testing.T) {
	before := map[string]any{"same": "x", "changed": 1, "gone": true, "number": 1, "deep": map[string]any{"a": []any{1, 2}}, "deeper": map[string]any{"a": 1}}
	after := map[string]any{"same": "x", "changed": 2, "new": "n", "number": 1.0, "deep": map[string]any{"a": []any{1, 2}}, "deeper": map[string]any{"a": 2}}
	got, _ := json.Marshal(Diff(before, after))
	want := `{"changed":{"from":1,"to":2},"deeper":{"from":{"a":1},"to":{"a":2}},"gone":{"from":true,"to":null},"new":{"from":null,"to":"n"}}`
	if string(got) != want {
		t.Fatalf("got %s", got)
	}
	if d := Diff(nil, nil); d == nil || len(d) != 0 {
		t.Fatalf("got %v", d)
	}
}

func capture(o RequestOptions, r *http.Request) RequestInfo {
	var got RequestInfo
	CaptureRequest(o)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = RequestFrom(r.Context()) })).
		ServeHTTP(httptest.NewRecorder(), r)
	return got
}

func TestCaptureRequestTakesTheAddressOfThePeer(t *testing.T) {
	proxies, err := ParsePrefixes("10.0.0.0/8, 192.168.1.5,fd00::/8 ,")
	if err != nil || len(proxies) != 3 {
		t.Fatalf("%v, %v", proxies, err)
	}
	if _, err := ParsePrefixes("10.0.0.0/8, nonsense"); err == nil {
		t.Fatal("nonsense is a network")
	}
	for name, tc := range map[string]struct {
		trusted   []netip.Prefix
		peer      string
		forwarded []string
		want      string
	}{
		"the peer":                                  {nil, "203.0.113.7:4711", nil, "203.0.113.7"},
		"a header and no proxy that is trusted":     {nil, "203.0.113.7:4711", []string{"1.2.3.4"}, "203.0.113.7"},
		"a header from a peer that is no proxy":     {proxies, "203.0.113.7:4711", []string{"1.2.3.4"}, "203.0.113.7"},
		"behind a proxy":                            {proxies, "10.1.2.3:80", []string{"203.0.113.7"}, "203.0.113.7"},
		"a client that sends a header to the proxy": {proxies, "10.1.2.3:80", []string{"1.2.3.4, 203.0.113.7"}, "203.0.113.7"},
		"behind two proxies":                        {proxies, "10.1.2.3:80", []string{"1.2.3.4, 203.0.113.7, 192.168.1.5"}, "203.0.113.7"},
		"two headers":                               {proxies, "10.1.2.3:80", []string{"1.2.3.4", "203.0.113.7, 192.168.1.5"}, "203.0.113.7"},
		"a proxy and no header":                     {proxies, "10.1.2.3:80", nil, "10.1.2.3"},
		"only proxies in the header":                {proxies, "10.1.2.3:80", []string{"10.9.9.9, 192.168.1.5"}, "10.9.9.9"},
		"nonsense before the proxies":               {proxies, "10.1.2.3:80", []string{"nonsense, 192.168.1.5"}, "192.168.1.5"},
		"an address before nonsense":                {proxies, "10.1.2.3:80", []string{"1.2.3.4, nonsense, 192.168.1.5"}, "192.168.1.5"},
		"an address with its port":                  {proxies, "10.1.2.3:80", []string{"203.0.113.7:51234, 192.168.1.5"}, "203.0.113.7"},
		"an IPv6 address with its port":             {proxies, "10.1.2.3:80", []string{"[2001:db8::7]:443"}, "2001:db8::7"},
		"a proxy with its port":                     {proxies, "10.1.2.3:80", []string{"203.0.113.7, 192.168.1.5:80"}, "203.0.113.7"},
		"a proxy written with the bits of a host":   {[]netip.Prefix{netip.MustParsePrefix("10.1.2.3/8")}, "10.9.9.9:80", []string{"203.0.113.7"}, "203.0.113.7"},
		"IPv6":                         {proxies, "[fd00::1]:80", []string{"2001:db8::7"}, "2001:db8::7"},
		"an IPv6 peer":                 {nil, "[2001:db8::7]:4711", nil, "2001:db8::7"},
		"an IPv4 peer written as IPv6": {proxies, "[::ffff:10.1.2.3]:80", []string{"::ffff:203.0.113.7"}, "203.0.113.7"},
		"no address":                   {nil, "@", nil, ""},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.peer
		for _, f := range tc.forwarded {
			r.Header.Add("X-Forwarded-For", f)
		}
		if got := capture(RequestOptions{TrustedProxies: tc.trusted}, r).IP; got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

func TestCaptureRequestTakesTheRest(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("User-Agent", strings.Repeat("ä", 200)) // 400 bytes
	r.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	got := capture(RequestOptions{}, r)
	if len(got.UserAgent) != maxUserAgent || got.UserAgent != strings.Repeat("ä", 128) {
		t.Fatalf("user agent of %d bytes", len(got.UserAgent))
	}
	if got.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" || len(got.RequestID) != 36 {
		t.Fatalf("%+v", got)
	}
	// The cut is not in the middle of a character.
	r.Header.Set("User-Agent", "x"+strings.Repeat("ä", 200))
	if got := capture(RequestOptions{}, r); got.UserAgent != "x"+strings.Repeat("ä", 127) {
		t.Fatalf("user agent of %d bytes", len(got.UserAgent))
	}

	for _, bad := range []string{"4bf92f3577b34da6a3ce929d0e0e4736", "00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01", "00-4bf9-00f067aa0ba902b7-01"} {
		r.Header.Set("traceparent", bad)
		if got := capture(RequestOptions{}, r); got.TraceID != "" {
			t.Errorf("traceparent %q gave the trace %q", bad, got.TraceID)
		}
	}

	// Bytes that are no text would fail the statement that records the entry.
	r.Header.Set("User-Agent", "curl\xff/8\x00")
	if got := capture(RequestOptions{}, r); got.UserAgent != "curl\uFFFD/8\uFFFD" {
		t.Fatalf("user agent %q", got.UserAgent)
	}

	// The id of the request: that of chi, else the header.
	r.Header.Set("X-Request-Id", strings.Repeat("h", 100))
	if got := capture(RequestOptions{}, r); got.RequestID != strings.Repeat("h", maxRequestID) {
		t.Fatalf("request id %q", got.RequestID)
	}
	withChi := r.WithContext(context.WithValue(r.Context(), chimw.RequestIDKey, "chi-1"))
	if got := capture(RequestOptions{}, withChi); got.RequestID != "chi-1" {
		t.Fatalf("request id %q", got.RequestID)
	}
	if got := RequestFrom(context.Background()); got != (RequestInfo{}) {
		t.Fatalf("%+v", got)
	}
}
