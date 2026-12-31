package tenancy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
)

// The codes that an API answers with, as a 403, when a tenant may not do something.
// The text of each error starts with its code; see ErrorCode.
const (
	CodeTenantSuspended = "tenant_suspended"
	CodeLimitExceeded   = "entitlement_limit_exceeded"
	CodeFeatureOff      = "feature_not_enabled"
)

// The values of Limit.Enforcement and of Limit.Scope.
const (
	EnforcementHard = "hard"
	EnforcementSoft = "soft"
	ScopeOrg        = "org"
	ScopeSubtree    = "subtree"
)

// Entitlements is the entitlement document of a tenant: what the platform lets it
// use. What a feature and a limit stand for is the business of the application.
type Entitlements struct {
	OrgID    string           `json:"org_id"`
	Version  int64            `json:"version"`
	Status   string           `json:"status"`
	Features map[string]bool  `json:"features"`
	Limits   map[string]Limit `json:"limits"`
}

// Limit is one limit of an entitlement document.
type Limit struct {
	// Value is nil when the document has none, or null. Such a limit is not enforced:
	// it is not a limit of 0.
	Value *int64 `json:"value"`
	// Enforcement is hard for a limit that refuses what goes beyond it, and soft for
	// one that the platform only bills.
	Enforcement string `json:"enforcement"`
	// Scope is org for a limit of the org alone, and subtree for one that it shares
	// with the orgs below.
	Scope string `json:"scope"`
	// PoolOrgID is the org whose subtree shares a limit of the scope subtree. "" is
	// the org of the document.
	PoolOrgID string `json:"pool_org_id,omitempty"`
}

// ParseEntitlements reads an entitlement document as a Tenant has it. No document,
// null and {} are a document without features and without limits. Members that are
// not known are ignored. A document that is no JSON object, or has a known member of
// another type, is an error.
func ParseEntitlements(raw json.RawMessage) (Entitlements, error) {
	var doc Entitlements
	if len(bytes.TrimSpace(raw)) == 0 {
		return doc, nil
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Entitlements{}, fmt.Errorf("tenancy: entitlement document: %w", err)
	}
	return doc, nil
}

// ErrFeatureOff says that the entitlements of the tenant do not turn the feature on.
var ErrFeatureOff = errors.New(CodeFeatureOff + ": the entitlements of the tenant do not have the feature")

// LimitExceededError says that what was asked for would go beyond a hard limit.
type LimitExceededError struct {
	// Key is the name of the limit.
	Key string
	// Limit is its value, Current what the orgs that share it use, and Requested what
	// was to be added.
	Limit, Current, Requested int64
}

func (e *LimitExceededError) Error() string {
	return fmt.Sprintf("%s: %s (limit %d, current %d, requested %d)", CodeLimitExceeded, e.Key, e.Limit, e.Current, e.Requested)
}

// ErrorCode returns the code for an error that says that a tenant may not do
// something: ErrTenantSuspended, a *LimitExceededError or ErrFeatureOff. It returns ""
// for every other error.
func ErrorCode(err error) string {
	var exceeded *LimitExceededError
	switch {
	case errors.Is(err, ErrTenantSuspended):
		return CodeTenantSuspended
	case errors.As(err, &exceeded):
		return CodeLimitExceeded
	case errors.Is(err, ErrFeatureOff):
		return CodeFeatureOff
	}
	return ""
}

// Counter says how much of a limit the orgs use together, such as the number of rows
// that they have in a table. The application writes it.
type Counter func(ctx context.Context, limit string, orgIDs []string) (int64, error)

// Enforcer checks what a tenant does against its entitlements. It reads them at every
// check, so that new entitlements apply at once in every process.
type Enforcer struct {
	// Tenant returns the tenant of an org, and ErrNotFound when the org is none.
	// Store.Get of the tenancy block fits.
	Tenant func(ctx context.Context, orgID string) (Tenant, error)
	// Subtree lists the orgs that share a limit of the scope subtree. Only CheckLimit
	// needs it, and Count.
	Subtree Subtree
	Count   Counter
	// Logger gets what a check could not apply. slog.Default() when nil.
	Logger *slog.Logger
}

// RequireFeature returns ErrFeatureOff unless the entitlements of the org turn the
// feature on. A feature is off where nothing says that it is on: for an org that is
// no tenant, for a tenant without entitlements, and for entitlements that cannot be
// read, which is logged as an error. Any other error means that the check could not
// be made.
func (e *Enforcer) RequireFeature(ctx context.Context, orgID, feature string) error {
	if e.Tenant == nil {
		return errors.New("tenancy: the Enforcer has no Tenant")
	}
	doc, ok, err := e.entitlements(ctx, orgID)
	if err != nil {
		return err
	}
	if !ok || !doc.Features[feature] {
		return ErrFeatureOff
	}
	return nil
}

// CheckLimit returns a *LimitExceededError when delta more of what the limit counts
// would go beyond a hard limit of the entitlements of the org, and nil when it may be
// added. Any other error means that the check could not be made: add nothing then.
// Call it before something is created, never for what exists.
//
// Nothing limits an org that is no tenant, a tenant whose entitlements do not have
// the limit, a limit that is not hard (the platform bills what goes beyond a soft
// one), or a delta of 0 or less. A mistake of the platform does not stop a tenant:
// entitlements that cannot be read, a negative value and a pool_org_id that is no
// UUID are logged as an error, and the limit is not enforced. A scope that is neither
// org nor subtree is logged as a warning, and the limit counts the org alone.
//
// shortcut: the check and the write that follows are two steps, so requests that
// arrive together can each pass and end above the limit. When a limit must hold
// exactly, let the writers of one pool wait for each other.
func (e *Enforcer) CheckLimit(ctx context.Context, orgID, limit string, delta int64) error {
	if e.Tenant == nil || e.Subtree == nil || e.Count == nil {
		return errors.New("tenancy: the Enforcer needs Tenant, Subtree and Count to check a limit")
	}
	if delta <= 0 {
		return nil
	}
	orgID, err := CanonicalOrgID(orgID)
	if err != nil {
		return err
	}
	doc, ok, err := e.entitlements(ctx, orgID)
	if err != nil || !ok {
		return err
	}
	l, ok := doc.Limits[limit]
	if !ok || l.Enforcement != EnforcementHard {
		return nil
	}
	log := e.logger().With("limit", limit, "org", orgID, "entitlements_version", doc.Version)
	switch {
	case l.Value == nil:
		log.Error("tenancy: a limit without a value is not enforced")
		return nil
	case *l.Value < 0:
		log.Error("tenancy: a limit with a negative value is not enforced", "value", *l.Value)
		return nil
	}
	value := *l.Value

	orgs := []string{orgID}
	switch l.Scope {
	case ScopeOrg:
	case ScopeSubtree:
		pool := orgID
		if l.PoolOrgID != "" {
			if pool, err = CanonicalOrgID(l.PoolOrgID); err != nil {
				log.Error("tenancy: a limit with a pool_org_id that is no UUID is not enforced")
				return nil
			}
		}
		if orgs, err = e.Subtree(ctx, pool); err != nil {
			return fmt.Errorf("tenancy: the orgs that share %s below %s: %w", limit, pool, err)
		}
		// The org uses the limit also when the platform named a pool that it is not
		// below.
		if !slices.Contains(orgs, orgID) {
			orgs = append(slices.Clip(orgs), orgID)
		}
	default:
		log.Warn("tenancy: a limit with an unknown scope counts the org alone", "scope", l.Scope)
	}

	current, err := e.Count(ctx, limit, orgs)
	if err != nil {
		return fmt.Errorf("tenancy: counting %s for org %s: %w", limit, orgID, err)
	}
	// Not current+delta, which can be more than an int64 holds.
	if current > value-delta {
		return &LimitExceededError{Key: limit, Limit: value, Current: current, Requested: delta}
	}
	return nil
}

// entitlements returns the document of the org. ok is false when the org is no
// tenant, or has a document that cannot be read.
func (e *Enforcer) entitlements(ctx context.Context, orgID string) (doc Entitlements, ok bool, err error) {
	t, err := e.Tenant(ctx, orgID)
	if errors.Is(err, ErrNotFound) {
		return doc, false, nil
	}
	if err != nil {
		return doc, false, fmt.Errorf("tenancy: the entitlements of org %s: %w", orgID, err)
	}
	if doc, err = ParseEntitlements(t.Entitlements); err != nil {
		e.logger().Error("tenancy: entitlements that cannot be read are not applied",
			"org", orgID, "entitlements_version", t.EntitlementsVersion, "error", err)
		return doc, false, nil
	}
	return doc, true, nil
}

func (e *Enforcer) logger() *slog.Logger {
	if e.Logger != nil {
		return e.Logger
	}
	return slog.Default()
}
