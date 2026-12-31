// Package tenancy has what an application needs when a platform pushes its tenants to
// it: the tenant document and its rules, the place of a tenant in the tree of orgs,
// and the orgs a request may see. The tenancy block vendors the tables and the store.
package tenancy

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/appsome/ix/runtime/auth"
)

// Status is where a tenant is in its life.
type Status string

const (
	StatusActive    Status = "active"
	StatusSuspended Status = "suspended"
	StatusCancelled Status = "cancelled"
	StatusPurging   Status = "purging"
	StatusPurged    Status = "purged"
)

// Gone reports whether the data of the tenant is being deleted, or is deleted. Such a
// tenant cannot come back.
func (s Status) Gone() bool { return s == StatusPurging || s == StatusPurged }

// Tenant is an org as this application knows it. The platform is the source of truth.
type Tenant struct {
	OrgID    string // a UUID in lower case
	ParentID string // "" for a root
	// Path is the labels of the orgs from the root to this one, joined by dots, as the
	// platform sent it with this tenant: it is not rewritten when an org above moves.
	// See OrgLabel.
	Path string
	// Version is that of the document the platform sent last, 0 when it sends none.
	Version             int64
	Slug                string
	OrgKey              string // "" when the product has none
	Status              Status
	Parties             json.RawMessage // a JSON array that only the application reads
	Entitlements        json.RawMessage
	EntitlementsVersion int64
	Config              json.RawMessage
	ConfigVersion       int64
	Hostnames           []string // normalized, in order
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

var (
	ErrNotFound  = errors.New("tenancy: tenant not found")
	ErrImmutable = errors.New("tenancy: slug and org_key cannot change")
	ErrGone      = errors.New("tenancy: tenant is being purged or is purged")
	ErrConflict  = errors.New("tenancy: slug, org_key or hostname in use by another tenant")
	ErrInvalid   = errors.New("tenancy: invalid tenant document")
	// ErrNotCancelled refuses the purge of a tenant that was not cancelled first.
	ErrNotCancelled = errors.New("tenancy: tenant is not cancelled")
)

// InvalidError is an ErrInvalid that names the field, as the document has it.
type InvalidError struct{ Field, Reason string }

func (e *InvalidError) Error() string        { return "tenancy: " + e.Field + " " + e.Reason }
func (e *InvalidError) Is(target error) bool { return target == ErrInvalid }

// The limits of a tenant document. A path is as deep as authz.Tree can be.
const (
	MaxHostnames  = 20
	MaxPathLabels = 32
)

var (
	pathPattern   = regexp.MustCompile(`^[0-9a-f]{32}(\.[0-9a-f]{32})*$`)
	slugPattern   = regexp.MustCompile(`^[a-z0-9-]{3,32}$`)
	orgKeyPattern = regexp.MustCompile(`^[a-z0-9]{4,8}$`)
	hostPattern   = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
)

// CanonicalOrgID is auth.CanonicalOrgID, with an *InvalidError.
func CanonicalOrgID(s string) (string, error) {
	id, err := auth.CanonicalOrgID(s)
	if err != nil {
		return "", &InvalidError{"org_id", "must be a UUID"}
	}
	return id, nil
}

// OrgLabel returns the label of an org in a path: its id as 32 hex digits.
func OrgLabel(orgID string) (string, error) {
	id, err := uuid.Parse(orgID)
	if err != nil {
		return "", &InvalidError{"org_id", "must be a UUID"}
	}
	return hex.EncodeToString(id[:]), nil
}

// ValidatePath checks the path of the org: labels from the root, the last that of the
// org, the one before it that of the parent, no org twice. A root has no parent and
// one label. The error is an *InvalidError.
func ValidatePath(path, orgID, parentID string) error {
	if !pathPattern.MatchString(path) {
		return &InvalidError{"path", "must be the labels of the orgs from the root to the tenant, separated by dots"}
	}
	labels := strings.Split(path, ".")
	if len(labels) > MaxPathLabels {
		return &InvalidError{"path", fmt.Sprintf("must not have more than %d labels", MaxPathLabels)}
	}
	if own, err := OrgLabel(orgID); err != nil || labels[len(labels)-1] != own {
		return &InvalidError{"path", "the last label must be the org of the tenant"}
	}
	seen := make(map[string]bool, len(labels))
	for _, label := range labels {
		if seen[label] {
			return &InvalidError{"path", "must not name an org twice"}
		}
		seen[label] = true
	}
	switch parent, err := OrgLabel(parentID); {
	case parentID == "" && len(labels) > 1:
		return &InvalidError{"parent_id", "is required when the path has more than one label"}
	case parentID == "":
		return nil
	case err != nil:
		return &InvalidError{"parent_id", "must be a UUID"}
	case len(labels) < 2 || labels[len(labels)-2] != parent:
		return &InvalidError{"parent_id", "must be the org of the label before the last one of the path"}
	}
	return nil
}

// ValidateIdentity checks the slug, the org key when there is one, and the hostnames,
// which it expects normalized. The error is an *InvalidError.
func ValidateIdentity(slug, orgKey string, hostnames []string) error {
	if !slugPattern.MatchString(slug) {
		return &InvalidError{"slug", "must match " + slugPattern.String()}
	}
	if orgKey != "" && !orgKeyPattern.MatchString(orgKey) {
		return &InvalidError{"org_key", "must match " + orgKeyPattern.String()}
	}
	if len(hostnames) > MaxHostnames {
		return &InvalidError{"hostnames", fmt.Sprintf("must not have more than %d entries", MaxHostnames)}
	}
	for _, host := range hostnames {
		if !hostPattern.MatchString(host) {
			return &InvalidError{"hostnames", fmt.Sprintf("%q is not a host name", host)}
		}
	}
	return nil
}

// NormalizeHost returns the host as tenants are found by it: lower case, without a
// port and without a dot at the end. What is no host stays as it is, for
// ValidateIdentity to refuse.
func NormalizeHost(host string) string {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	// Only digits are a port: the last colon of "https://a.example" is not before one.
	if h, port, err := net.SplitHostPort(host); err == nil && strings.Trim(port, "0123456789") == "" {
		host = h
	}
	return strings.TrimSuffix(host, ".")
}
