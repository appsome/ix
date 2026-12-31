// Package events carries the domain events of a service to other services: the
// CloudEvents envelope, the NATS subjects and the URNs of resources (this file), the
// stream (stream.go), a relay that publishes the rows of an outbox table in order
// (relay.go), and durable consumers (consume.go).
//
// The package has no SQL. The outbox block of ix vendors the table, its queries and a
// store that implements Source and Inbox.
//
// One service is one product, a short name such as "billing". Its events have the
// type "<product>.<event>", the source "urn:<product>", the subject
// "<product>.<event>.<org_id>" on NATS, and live in the stream "<PRODUCT>_EVENTS".
package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/appsome/ix/runtime/auth"
)

// ContentType is the Content-Type header of a published event: CloudEvents in
// structured JSON.
const ContentType = "application/cloudevents+json"

// MaxData is the largest Data of an event, in bytes.
const MaxData = 512 << 10

var (
	productPattern = regexp.MustCompile(`^[a-z][a-z0-9]{1,15}$`)
	typePattern    = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)*$`)
	// An org id is one token of a NATS subject; a UUID is one.
	orgPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// Event is one domain event, as a service records it.
type Event struct {
	ID          string          // UUID; NewEvent makes one
	Type        string          // without the product, e.g. "session.started"
	OrgID       string          // the org the event belongs to; required
	Subject     string          // URN of the resource; optional
	Actor       string          // who caused it: "user:<sub>", "svc:<name>"; optional
	Traceparent string          // W3C traceparent of the change; optional
	Time        time.Time       // when it happened
	Data        json.RawMessage // a JSON object
}

// CloudEvent is the structured CloudEvents 1.0 JSON of an event, with the extension
// attributes orgid, actor and traceparent. The order of the fields is the order of the
// JSON, which other services compare byte for byte.
type CloudEvent struct {
	SpecVersion     string          `json:"specversion"` // "1.0"
	ID              string          `json:"id"`
	Source          string          `json:"source"` // "urn:<product>"
	Type            string          `json:"type"`   // "<product>.<event>"
	Subject         string          `json:"subject,omitempty"`
	Time            time.Time       `json:"time"` // UTC
	DataContentType string          `json:"datacontenttype"`
	OrgID           string          `json:"orgid"`
	Actor           string          `json:"actor,omitempty"`
	Traceparent     string          `json:"traceparent,omitempty"`
	Data            json.RawMessage `json:"data"`
}

// NewEvent returns a valid event of type typ in the org, with data as JSON. The id is
// a new UUIDv7 and the time now. The actor is that of WithActor, else the
// EffectiveActor of the auth.Principal of ctx; the traceparent is that of
// WithTraceparent.
func NewEvent(ctx context.Context, typ, orgID string, data any) (Event, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return Event{}, fmt.Errorf("events: data of %s: %w", typ, err)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Event{}, fmt.Errorf("events: %w", err)
	}
	e := Event{
		ID:          id.String(),
		Type:        typ,
		OrgID:       orgID,
		Actor:       ActorFrom(ctx),
		Traceparent: TraceparentFrom(ctx),
		Time:        time.Now().UTC().Truncate(time.Microsecond), // what a timestamptz keeps
		Data:        raw,
	}
	if e.Actor == "" {
		if p, ok := auth.PrincipalFrom(ctx); ok {
			e.Actor = p.EffectiveActor()
		}
	}
	return e, e.Validate()
}

// Validate says what is wrong with the event, or nil.
func (e Event) Validate() error {
	var errs []error
	if _, err := uuid.Parse(e.ID); err != nil {
		errs = append(errs, fmt.Errorf("id %q is not a UUID", e.ID))
	}
	if !typePattern.MatchString(e.Type) {
		errs = append(errs, fmt.Errorf("type %q is not lower-case words with dots", e.Type))
	}
	if !orgPattern.MatchString(e.OrgID) {
		errs = append(errs, fmt.Errorf("org id %q is not 1 to 64 letters, digits, _ or -", e.OrgID))
	}
	if e.Subject != "" {
		if _, _, _, _, err := ParseURN(e.Subject); err != nil {
			errs = append(errs, fmt.Errorf("subject: %w", err))
		}
	}
	if e.Time.IsZero() {
		errs = append(errs, errors.New("no time"))
	}
	if len(e.Data) > MaxData {
		errs = append(errs, fmt.Errorf("data has %d bytes, more than %d", len(e.Data), MaxData))
	} else if !isObject(e.Data) {
		errs = append(errs, errors.New("data is not a JSON object"))
	}
	if errs != nil {
		return fmt.Errorf("events: %w", errors.Join(errs...))
	}
	return nil
}

func isObject(data json.RawMessage) bool {
	var v map[string]json.RawMessage
	return json.Unmarshal(data, &v) == nil && v != nil
}

// Envelope returns the CloudEvent of e for the product.
func Envelope(product string, e Event) CloudEvent {
	return CloudEvent{
		SpecVersion:     "1.0",
		ID:              e.ID,
		Source:          "urn:" + product,
		Type:            product + "." + e.Type,
		Subject:         e.Subject,
		Time:            e.Time.UTC(),
		DataContentType: "application/json",
		OrgID:           e.OrgID,
		Actor:           e.Actor,
		Traceparent:     e.Traceparent,
		Data:            e.Data,
	}
}

// NATSSubject is the subject of e on NATS: "<product>.<type>.<org_id>". A type with
// dots gives more tokens: "billing.invoice.paid.<org_id>".
func NATSSubject(product string, e Event) string {
	return product + "." + e.Type + "." + e.OrgID
}

// URN names a resource: "urn:<product>:<org_id>:<type>/<id>". The parts are used as
// they are.
func URN(product, orgID, resourceType, id string) string {
	return "urn:" + product + ":" + orgID + ":" + resourceType + "/" + id
}

// ParseURN splits a URN of URN. The id is everything after the first slash.
func ParseURN(s string) (product, orgID, resourceType, id string, err error) {
	rest, ok := strings.CutPrefix(s, "urn:")
	parts := strings.SplitN(rest, ":", 3)
	if !ok || len(parts) != 3 {
		return "", "", "", "", fmt.Errorf("%q is not urn:<product>:<org_id>:<type>/<id>", s)
	}
	product, orgID = parts[0], parts[1]
	resourceType, id, ok = strings.Cut(parts[2], "/")
	switch {
	case !ValidProduct(product):
		err = fmt.Errorf("%q: product %q is not 2 to 16 lower-case letters and digits", s, product)
	case !orgPattern.MatchString(orgID):
		err = fmt.Errorf("%q: org id %q is not 1 to 64 letters, digits, _ or -", s, orgID)
	case !ok || resourceType == "" || id == "":
		err = fmt.Errorf("%q has no <type>/<id>", s)
	}
	if err != nil {
		return "", "", "", "", err
	}
	return product, orgID, resourceType, id, nil
}

// ValidProduct reports whether s can be a product: 2 to 16 lower-case letters and
// digits, starting with a letter.
func ValidProduct(s string) bool { return productPattern.MatchString(s) }

// ValidType reports whether s can be the type of an event, without the product:
// lower-case words of letters, digits and _, joined by dots, such as "invoice.paid".
func ValidType(s string) bool { return typePattern.MatchString(s) }

// Published is an event with its number in the order of publishing.
type Published struct {
	Seq int64
	Event
}

// Replay asks for events that were published: up to Limit of them with a number
// above After, in the order of publishing. OrgIDs and Types (without the product)
// narrow it down; an empty list is all of them.
type Replay struct {
	After  int64
	Limit  int
	OrgIDs []string
	Types  []string
}

type (
	actorKey       struct{}
	traceparentKey struct{}
)

// WithActor names who causes the changes made with ctx, for the events that NewEvent
// makes with it. It wins over the principal of the request.
func WithActor(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, actorKey{}, actor)
}

// ActorFrom returns the actor of WithActor, or "".
func ActorFrom(ctx context.Context) string {
	actor, _ := ctx.Value(actorKey{}).(string)
	return actor
}

// WithTraceparent sets the W3C traceparent that NewEvent puts in events.
func WithTraceparent(ctx context.Context, traceparent string) context.Context {
	return context.WithValue(ctx, traceparentKey{}, traceparent)
}

// TraceparentFrom returns the traceparent of WithTraceparent, or "".
func TraceparentFrom(ctx context.Context) string {
	tp, _ := ctx.Value(traceparentKey{}).(string)
	return tp
}
