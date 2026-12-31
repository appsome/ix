package tenancy

import "encoding/json"

// PutInput is the document of a tenant, as the platform sent it.
type PutInput struct {
	Path, ParentID, Slug, OrgKey string
	Hostnames                    []string
	Parties                      json.RawMessage // a JSON array; nil is none
	// Version puts the documents of one tenant in order: a document with a lower
	// version than the stored one changes nothing. A platform that sends none (0)
	// has to send the puts of one tenant in order.
	Version int64
	// Entitlements and Config are nil when the document has none: then what is stored
	// stays, and the version next to it means nothing.
	Entitlements, Config               json.RawMessage
	EntitlementsVersion, ConfigVersion int64
}

// PutResult says what a put did.
type PutResult struct {
	Tenant  Tenant
	Created bool
	// Stale is true when the document was older than the stored one: nothing changed,
	// and Tenant is the stored one.
	Stale bool
	// EntitlementsApplied and ConfigApplied are false when the document had none, or
	// an older version than the stored one.
	EntitlementsApplied, ConfigApplied bool
}
