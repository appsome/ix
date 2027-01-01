// Package audit describes who changed what: an Entry that fills itself from the
// request, and helpers for what it says changed. It has no SQL; the audit block
// vendors the table and a store that records an entry in the transaction of the change.
package audit

import (
	"bytes"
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

// The outcomes of what an entry describes.
const (
	OutcomeOK     = "ok"     // it was done
	OutcomeDenied = "denied" // the actor was not allowed to
	OutcomeError  = "error"  // it failed
)

// MaxChangesBytes is the most the changes of an entry may be, as JSON.
const MaxChangesBytes = 64 << 10

// Redacted is what Redact puts in the place of a value.
const Redacted = "[redacted]"

// maxText is the most bytes of the actor, whom it acts for, the type of the entity and
// its id. A longer one is cut: a value of an index has a limit.
const maxText = 256

var (
	// ErrNoActor refuses an entry that does not say who did it. A job that acts for
	// nobody names itself: Actor "svc:<name>".
	ErrNoActor = errors.New("audit: an entry needs an actor")
	// ErrInvalid is wrapped by every other error of Fill.
	ErrInvalid = errors.New("audit: invalid entry")

	actionPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)
)

// Entry is one thing somebody did. The zero value of a field means "fill it in".
type Entry struct {
	ID string    // a UUID; made when empty
	At time.Time // now when zero; kept in UTC, to the microsecond
	// OrgID is the org the change belongs to: that of the principal when empty, and
	// "" for what belongs to no org.
	OrgID string
	// Actor is who did it: the effective actor of the principal when empty.
	Actor string
	// OnBehalfOf is whom the actor acted for: the subject of the principal when
	// somebody acts for it and Actor is that somebody, else "".
	OnBehalfOf string
	// Action is "<area>.<verb>" in lower case, such as "invoice.void". Required.
	Action     string
	EntityType string
	EntityID   string
	// Changes says what changed; see Diff and Redact. Never a secret.
	Changes map[string]any
	// Actor, OnBehalfOf, EntityType and EntityID have at most 256 bytes each; Fill cuts
	// what is longer.
	Request RequestInfo // that of the context when empty
	Outcome string      // OutcomeOK when empty
}

// RequestInfo is where a request came from.
type RequestInfo struct {
	IP        string // "" when not known
	UserAgent string
	RequestID string
	TraceID   string // of the W3C traceparent
}

type requestKey struct{}

// WithRequest keeps r for the entries that are filled with ctx. CaptureRequest does
// it for an HTTP request.
func WithRequest(ctx context.Context, r RequestInfo) context.Context {
	return context.WithValue(ctx, requestKey{}, r)
}

// RequestFrom returns what WithRequest kept, or the zero value.
func RequestFrom(ctx context.Context) RequestInfo {
	r, _ := ctx.Value(requestKey{}).(RequestInfo)
	return r
}

// Fill puts in what the entry left empty, from the principal and the request of ctx,
// and checks it. What the entry says itself always wins. An error wraps ErrInvalid,
// or is ErrNoActor.
func (e *Entry) Fill(ctx context.Context) error {
	if e.ID == "" {
		e.ID = uuid.NewString()
	} else if id, err := uuid.Parse(e.ID); err != nil {
		return fmt.Errorf("%w: the id %q is no UUID", ErrInvalid, e.ID)
	} else {
		e.ID = id.String()
	}
	if e.At.IsZero() {
		e.At = time.Now()
	}
	// A timestamptz keeps microseconds: what is read back equals what was written.
	e.At = e.At.UTC().Truncate(time.Microsecond)

	if p, ok := auth.PrincipalFrom(ctx); ok {
		if e.OrgID == "" {
			e.OrgID = p.OrgID
		}
		if e.Actor == "" {
			e.Actor = p.EffectiveActor()
		}
		// Also when the entry names the actor itself, as the auditor of authz does.
		if e.OnBehalfOf == "" && e.Actor == p.EffectiveActor() && e.Actor != p.Subject {
			e.OnBehalfOf = p.Subject
		}
	}
	// What the database refuses would lose the entry, and with Record the change.
	for _, text := range []*string{&e.Actor, &e.OnBehalfOf, &e.EntityType, &e.EntityID} {
		*text = cut(*text, maxText)
	}
	if e.Actor == "" {
		return ErrNoActor
	}
	if !actionPattern.MatchString(e.Action) {
		return fmt.Errorf(`%w: the action %q is not "<area>.<verb>" in lower case`, ErrInvalid, e.Action)
	}
	switch e.Outcome {
	case "":
		e.Outcome = OutcomeOK
	case OutcomeOK, OutcomeDenied, OutcomeError:
	default:
		return fmt.Errorf("%w: the outcome %q is not ok, denied or error", ErrInvalid, e.Outcome)
	}
	if e.Request == (RequestInfo{}) {
		e.Request = RequestFrom(ctx)
	}
	e.Request.UserAgent = cut(e.Request.UserAgent, maxUserAgent)
	e.Request.RequestID = cut(e.Request.RequestID, maxRequestID)
	e.Request.TraceID = cut(e.Request.TraceID, maxRequestID)
	if e.Changes == nil {
		e.Changes = map[string]any{}
	}
	raw, err := json.Marshal(e.Changes)
	if err != nil {
		return fmt.Errorf("%w: the changes are no JSON: %v", ErrInvalid, err)
	}
	if bytes.Contains(raw, []byte(`\u0000`)) {
		// A string of jsonb cannot hold a NUL.
		if plain, err := fromJSON(raw); err == nil {
			e.Changes = scrub(plain, nil).(map[string]any)
			raw, _ = json.Marshal(e.Changes)
		}
	}
	if len(raw) > MaxChangesBytes {
		return fmt.Errorf("%w: the changes are %d bytes of JSON, more than %d", ErrInvalid, len(raw), MaxChangesBytes)
	}
	return nil
}

// Redact returns a copy of changes in which the value of each of keys is Redacted,
// at any depth, also inside structs, typed maps and slices. Use it for whatever must
// not be read in an audit log: a password, a token, a key. The copy holds what JSON
// makes of changes: maps, slices, strings, json.Number, bools and nil.
func Redact(changes map[string]any, keys ...string) map[string]any {
	secret := make(map[string]bool, len(keys))
	for _, k := range keys {
		secret[k] = true
	}
	if raw, err := json.Marshal(changes); err == nil {
		if plain, err := fromJSON(raw); err == nil {
			return scrub(plain, secret).(map[string]any)
		}
	}
	return scrub(changes, secret).(map[string]any) // no JSON: Fill refuses it
}

// fromJSON decodes an object, with its numbers as they are written.
func fromJSON(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	return out, dec.Decode(&out)
}

// scrub returns a copy of v, a value as JSON decodes it, with Redacted for the values
// of the keys in secret, and with U+FFFD for each NUL, which jsonb refuses.
func scrub(v any, secret map[string]bool) any {
	switch v := v.(type) {
	case string:
		return strings.ReplaceAll(v, "\x00", "\uFFFD")
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			if secret[k] {
				out[scrub(k, nil).(string)] = Redacted
			} else {
				out[scrub(k, nil).(string)] = scrub(item, secret)
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = scrub(item, secret)
		}
		return out
	}
	return v
}

// Diff returns what differs between before and after: {"key": {"from": x, "to": y}}
// for each key whose value changed, with a nil "from" for a key that is new and a nil
// "to" for a key that is gone. Values are compared as the JSON they make, so 1 and 1.0
// are equal, and so are two maps with the same content.
func Diff(before, after map[string]any) map[string]any {
	diff := map[string]any{}
	for k, from := range before {
		if to, ok := after[k]; !ok || !sameJSON(from, to) {
			diff[k] = map[string]any{"from": from, "to": to}
		}
	}
	for k, to := range after {
		if _, ok := before[k]; !ok {
			diff[k] = map[string]any{"from": nil, "to": to}
		}
	}
	return diff
}

func sameJSON(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}
