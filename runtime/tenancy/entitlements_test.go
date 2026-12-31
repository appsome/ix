package tenancy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/appsome/ix/runtime/auth"
)

func TestOnlyAnActiveTenantChangesData(t *testing.T) {
	down := errors.New("no database")
	statuses := map[string]Status{root: StatusActive, child: StatusSuspended}
	s := NewScoper(
		func(context.Context, string) ([]string, error) { return []string{root, child}, nil },
		func(_ context.Context, org string) (Status, error) {
			if org == "down" {
				return "", down
			}
			if status, ok := statuses[org]; ok {
				return status, nil
			}
			return "", fmt.Errorf("status: %w", ErrNotFound)
		})
	ctx := context.Background()

	for status, writable := range map[Status]bool{
		StatusActive: true, StatusSuspended: false, StatusCancelled: false,
		StatusPurging: false, StatusPurged: false, "a later status": false, "": false,
	} {
		statuses[other] = status
		if err := s.CheckWritable(ctx, other); (err == nil) != writable || !writable && !errors.Is(err, ErrTenantSuspended) {
			t.Errorf("status %q: %v", status, err)
		}
	}
	delete(statuses, other)
	if err := s.CheckWritable(ctx, other); err != nil {
		t.Errorf("an org that is no tenant: %v", err)
	}
	// A status that cannot be read stops the write, and is no suspension.
	if err := s.CheckWritable(ctx, "down"); !errors.Is(err, down) || errors.Is(err, ErrTenantSuspended) {
		t.Errorf("a failing lookup: %v", err)
	}
	if err := NewScoper(nil, nil).CheckWritable(ctx, child); err != nil {
		t.Errorf("without a status: %v", err)
	}

	// The target of a write must be active. Reading goes on.
	parent := as(root, auth.OrgScopeSubtree)
	if org, err := s.TargetOrg(parent, child); org != "" || !errors.Is(err, ErrTenantSuspended) {
		t.Errorf("a write to a suspended tenant: %q (%v)", org, err)
	}
	if org, err := s.TargetOrg(parent, ""); org != root || err != nil {
		t.Errorf("a write to the active org of the caller: %q (%v)", org, err)
	}
	if org, err := s.TargetOrg(as(child, auth.OrgScopeSelf), ""); org != "" || !errors.Is(err, ErrTenantSuspended) {
		t.Errorf("a write of a suspended tenant to itself: %q (%v)", org, err)
	}
	if in, err := s.InScope(as(child, auth.OrgScopeSelf), child); !in || err != nil {
		t.Errorf("a suspended tenant does not see itself: %v (%v)", in, err)
	}
	// Out of scope comes first: a caller does not learn the status of an org that it
	// may not see.
	if _, err := s.TargetOrg(as(other, auth.OrgScopeSelf), child); !errors.Is(err, ErrOutOfScope) {
		t.Errorf("a suspended tenant out of scope: %v", err)
	}
}

func TestParseEntitlements(t *testing.T) {
	for _, empty := range []string{"", "  ", "null", "{}"} {
		if doc, err := ParseEntitlements([]byte(empty)); err != nil || doc.Features != nil || doc.Limits != nil {
			t.Errorf("%q: %+v (%v)", empty, doc, err)
		}
	}
	doc, err := ParseEntitlements([]byte(`{
		"org_id": "` + root + `", "version": 7, "status": "active", "a later member": [1],
		"features": {"exports": true, "sso": false},
		"limits": {"seats": {"value": 10, "enforcement": "hard", "scope": "subtree", "pool_org_id": "` + other + `"}}
	}`))
	seats := doc.Limits["seats"]
	if err != nil || doc.OrgID != root || doc.Version != 7 || doc.Status != "active" ||
		!doc.Features["exports"] || doc.Features["sso"] || seats.Value == nil || *seats.Value != 10 ||
		seats.Enforcement != EnforcementHard || seats.Scope != ScopeSubtree || seats.PoolOrgID != other {
		t.Fatalf("%+v (%v)", doc, err)
	}
	// No value and null are read, and are not a value of 0.
	for _, none := range []string{`{"limits": {"seats": {"enforcement": "hard"}}}`, `{"limits": {"seats": {"value": null}}}`} {
		if doc, err := ParseEntitlements([]byte(none)); err != nil || doc.Limits["seats"].Value != nil {
			t.Errorf("%s: %+v (%v)", none, doc, err)
		}
	}
	for _, bad := range []string{`[]`, `5`, `{`, `{"features": ["exports"]}`, `{"features": {"exports": "yes"}}`,
		`{"limits": {"seats": 10}}`, `{"limits": {"seats": {"value": "10"}}}`, `{"limits": {"seats": {"value": 1.5}}}`} {
		if _, err := ParseEntitlements([]byte(bad)); err == nil {
			t.Errorf("%s is read", bad)
		}
	}
}

func TestErrorCode(t *testing.T) {
	for want, err := range map[string]error{
		"tenant_suspended":           fmt.Errorf("create: %w", ErrTenantSuspended),
		"entitlement_limit_exceeded": fmt.Errorf("create: %w", &LimitExceededError{Key: "seats", Limit: 2, Current: 2, Requested: 1}),
		"feature_not_enabled":        fmt.Errorf("export: %w", ErrFeatureOff),
	} {
		// The text starts with the code, for an API that answers with the text.
		if got := ErrorCode(err); got != want || !strings.HasPrefix(errors.Unwrap(err).Error(), want+": ") {
			t.Errorf("%v: code %q, want %q", err, got, want)
		}
	}
	for _, err := range []error{nil, ErrOutOfScope, ErrNotFound, errors.New("tenant_suspended")} {
		if got := ErrorCode(err); got != "" {
			t.Errorf("%v has the code %q", err, got)
		}
	}
	if got := (&LimitExceededError{Key: "seats", Limit: 2, Current: 1, Requested: 3}).Error(); got != "entitlement_limit_exceeded: seats (limit 2, current 1, requested 3)" {
		t.Error(got)
	}
}

// enforcer has one tenant, root, with the entitlements, and says in counted which
// orgs it was asked to count.
func enforcer(entitlements string, used int64, counted *[]string, log *bytes.Buffer) *Enforcer {
	return &Enforcer{
		Tenant: func(_ context.Context, org string) (Tenant, error) {
			if org != root {
				return Tenant{}, fmt.Errorf("get: %w", ErrNotFound)
			}
			return Tenant{OrgID: root, Entitlements: []byte(entitlements)}, nil
		},
		Subtree: func(_ context.Context, org string) ([]string, error) {
			switch org {
			case root:
				return []string{root, child}, nil
			case other:
				return []string{other}, nil // root is not below it
			}
			return nil, nil
		},
		Count: func(_ context.Context, limit string, orgs []string) (int64, error) {
			if limit != "seats" {
				return 0, errors.New("counted " + limit)
			}
			*counted = orgs
			return used, nil
		},
		Logger: slog.New(slog.NewTextHandler(log, nil)),
	}
}

func TestCheckLimit(t *testing.T) {
	ctx := context.Background()
	limit := func(value int64, rest string) string {
		return fmt.Sprintf(`{"version": 3, "limits": {"seats": {"value": %d%s}}}`, value, rest)
	}
	hard := `, "enforcement": "hard", "scope": "org"`
	for name, tc := range map[string]struct {
		entitlements string
		org          string
		used, delta  int64
		exceeded     bool
		counted      []string // nil when nothing is counted
		logged       string
		limit        int64 // of the error
	}{
		"below a hard limit":          {limit(10, hard), root, 8, 1, false, []string{root}, "", 0},
		"up to a hard limit":          {limit(10, hard), root, 8, 2, false, []string{root}, "", 0},
		"beyond a hard limit":         {limit(10, hard), root, 8, 3, true, []string{root}, "", 10},
		"at a hard limit":             {limit(10, hard), root, 10, 1, true, []string{root}, "", 10},
		"a limit of nothing":          {limit(0, hard), root, 0, 1, true, []string{root}, "", 0},
		"more than a number holds":    {limit(10, hard), root, 1, math.MaxInt64, true, []string{root}, "", 10},
		"an upper-case org":           {limit(10, hard), strings.ToUpper(root), 10, 1, true, []string{root}, "", 10},
		"nothing to add":              {limit(10, hard), root, 99, 0, false, nil, "", 0},
		"something to take away":      {limit(10, hard), root, 99, -1, false, nil, "", 0},
		"a soft limit":                {limit(10, `, "enforcement": "soft", "scope": "org"`), root, 99, 1, false, nil, "", 0},
		"no enforcement":              {limit(10, `, "scope": "org"`), root, 99, 1, false, nil, "", 0},
		"another limit":               {`{"limits": {"sites": {"value": 1, "enforcement": "hard"}}}`, root, 99, 1, false, nil, "", 0},
		"no entitlements":             {`{}`, root, 99, 1, false, nil, "", 0},
		"an org that is no tenant":    {limit(10, hard), child, 99, 1, false, nil, "", 0},
		"entitlements of another era": {`{"limits": "none"}`, root, 99, 1, false, nil, "cannot be read", 0},
		"a negative limit":            {limit(-1, hard), root, 0, 1, false, nil, "negative value", 0},
		// A limit that has no value is not a limit of 0.
		"a hard limit without a value": {`{"limits": {"seats": {"enforcement": "hard", "scope": "org"}}}`, root, 0, 1, false, nil, "without a value", 0},
		"a hard limit of null":         {`{"limits": {"seats": {"value": null, "enforcement": "hard", "scope": "org"}}}`, root, 0, 1, false, nil, "without a value", 0},
		"a soft limit without a value": {`{"limits": {"seats": {"enforcement": "soft"}}}`, root, 99, 1, false, nil, "", 0},
		"shared with the orgs below":   {limit(10, `, "enforcement": "hard", "scope": "subtree"`), root, 10, 1, true, []string{root, child}, "", 10},
		"shared in the pool of another org": {limit(10, `, "enforcement": "hard", "scope": "subtree", "pool_org_id": "`+strings.ToUpper(other)+`"`),
			root, 10, 1, true, []string{other, root}, "", 10},
		"a pool that is no org":   {limit(10, `, "enforcement": "hard", "scope": "subtree", "pool_org_id": "acme"`), root, 99, 1, false, nil, "pool_org_id", 0},
		"a pool of the scope org": {limit(10, `, "enforcement": "hard", "scope": "org", "pool_org_id": "`+other+`"`), root, 10, 1, true, []string{root}, "", 10},
		"a scope of a later day":  {limit(10, `, "enforcement": "hard", "scope": "region"`), root, 10, 1, true, []string{root}, "unknown scope", 10},
		"no scope":                {limit(10, `, "enforcement": "hard"`), root, 10, 1, true, []string{root}, "unknown scope", 10},
	} {
		var counted []string
		var log bytes.Buffer
		err := enforcer(tc.entitlements, tc.used, &counted, &log).CheckLimit(ctx, tc.org, "seats", tc.delta)
		var exceeded *LimitExceededError
		if errors.As(err, &exceeded) != tc.exceeded || err != nil && !tc.exceeded {
			t.Errorf("%s: %v", name, err)
		}
		if tc.exceeded && (exceeded == nil || *exceeded != LimitExceededError{Key: "seats", Limit: tc.limit, Current: tc.used, Requested: tc.delta}) {
			t.Errorf("%s: the error is %+v", name, exceeded)
		}
		if !slices.Equal(counted, tc.counted) {
			t.Errorf("%s: counted %v, want %v", name, counted, tc.counted)
		}
		if tc.logged == "" && log.Len() > 0 || !strings.Contains(log.String(), tc.logged) {
			t.Errorf("%s: logged %q, want %q", name, log.String(), tc.logged)
		}
	}
}

func TestACheckThatCannotBeMadeIsAnError(t *testing.T) {
	ctx := context.Background()
	down := errors.New("no database")
	hard := `{"limits": {"seats": {"value": 10, "enforcement": "hard", "scope": "subtree"}}}`
	var counted []string
	var log bytes.Buffer

	e := enforcer(hard, 0, &counted, &log)
	e.Tenant = func(context.Context, string) (Tenant, error) { return Tenant{}, down }
	e.Count = func(context.Context, string, []string) (int64, error) { return 0, nil }
	if err := e.CheckLimit(ctx, root, "seats", 1); !errors.Is(err, down) {
		t.Errorf("no tenant store: %v", err)
	}
	if err := e.RequireFeature(ctx, root, "exports"); !errors.Is(err, down) || errors.Is(err, ErrFeatureOff) {
		t.Errorf("no tenant store, for a feature: %v", err)
	}

	e = enforcer(hard, 0, &counted, &log)
	e.Subtree = func(context.Context, string) ([]string, error) { return nil, down }
	if err := e.CheckLimit(ctx, root, "seats", 1); !errors.Is(err, down) {
		t.Errorf("no subtree: %v", err)
	}

	e = enforcer(hard, 0, &counted, &log)
	e.Count = func(context.Context, string, []string) (int64, error) { return 0, down }
	var exceeded *LimitExceededError
	if err := e.CheckLimit(ctx, root, "seats", 1); !errors.Is(err, down) || errors.As(err, &exceeded) {
		t.Errorf("no counter: %v", err)
	}

	if err := enforcer(hard, 0, &counted, &log).CheckLimit(ctx, "acme", "seats", 1); !errors.Is(err, ErrInvalid) {
		t.Errorf("an org that is no UUID: %v", err)
	}
	for name, e := range map[string]*Enforcer{
		"no tenant":  {Subtree: e.Subtree, Count: e.Count},
		"no subtree": {Tenant: e.Tenant, Count: e.Count},
		"no counter": {Tenant: e.Tenant, Subtree: e.Subtree},
	} {
		if err := e.CheckLimit(ctx, root, "seats", 1); err == nil {
			t.Errorf("an Enforcer with %s checks a limit", name)
		}
	}
	if err := (&Enforcer{}).RequireFeature(ctx, root, "exports"); err == nil || errors.Is(err, ErrFeatureOff) {
		t.Errorf("an Enforcer with no tenant checks a feature: %v", err)
	}
	if log.Len() > 0 {
		t.Errorf("logged %q", log.String())
	}
}

func TestRequireFeature(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		entitlements, org string
		on                bool
		logged            string
	}{
		"on":                               {`{"features": {"exports": true}}`, root, true, ""},
		"off":                              {`{"features": {"exports": false}}`, root, false, ""},
		"another feature":                  {`{"features": {"sso": true}}`, root, false, ""},
		"no features":                      {`{"version": 1}`, root, false, ""},
		"no entitlements":                  {``, root, false, ""},
		"an org that is no tenant":         {`{"features": {"exports": true}}`, child, false, ""},
		"entitlements that cannot be read": {`{"features": ["exports"]}`, root, false, "cannot be read"},
	} {
		var counted []string
		var log bytes.Buffer
		// A feature needs no Subtree and no Count.
		e := enforcer(tc.entitlements, 0, &counted, &log)
		e.Subtree, e.Count = nil, nil
		err := e.RequireFeature(ctx, tc.org, "exports")
		if (err == nil) != tc.on || !tc.on && !errors.Is(err, ErrFeatureOff) {
			t.Errorf("%s: %v", name, err)
		}
		if tc.logged == "" && log.Len() > 0 || !strings.Contains(log.String(), tc.logged) {
			t.Errorf("%s: logged %q, want %q", name, log.String(), tc.logged)
		}
	}
}
