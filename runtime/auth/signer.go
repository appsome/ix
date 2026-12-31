package auth

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const defaultSignLifetime = 60 * time.Second

// SignerOptions configures a Signer.
type SignerOptions struct {
	Issuer string  // required: "iss" of every token
	Keys   *KeySet // required

	// DefaultLifetime is used by a request without one. Zero is 60 seconds.
	DefaultLifetime time.Duration
	// MaxLifetime is the longest lifetime a request may ask for. Zero is 120
	// seconds, the longest a JWKSVerifier accepts by default.
	MaxLifetime time.Duration
	// Now is the clock. Nil is time.Now.
	Now func() time.Time
}

// SignRequest describes one token.
type SignRequest struct {
	Subject  string // required
	Audience string // required: the one service the token is for
	Actor    string // who acts as Subject, if anybody does
	OrgID    string // a UUID
	OrgScope OrgScope
	Perms    []string
	Lifetime time.Duration // zero is the signer's default
	// Extra holds claims of the project's own. It must not name a claim that
	// has a field here or that the signer sets.
	Extra map[string]any
}

// Signer issues short-lived tokens that other services check with a
// JWKSVerifier.
type Signer struct{ opts SignerOptions }

// NewSigner checks the options.
func NewSigner(opts SignerOptions) (*Signer, error) {
	if opts.Issuer == "" || opts.Keys == nil {
		return nil, errors.New("auth: a signer needs an issuer and a key set")
	}
	if opts.DefaultLifetime == 0 {
		opts.DefaultLifetime = defaultSignLifetime
	}
	if opts.MaxLifetime == 0 {
		opts.MaxLifetime = defaultMaxLifetime
	}
	if opts.DefaultLifetime < time.Second || opts.DefaultLifetime > opts.MaxLifetime {
		return nil, errors.New("auth: the default lifetime must be between a second and the maximum")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Signer{opts: opts}, nil
}

// Sign issues a token and returns it with the principal a verifier will see, for
// the caller's log.
func (s *Signer) Sign(req SignRequest) (string, *Principal, error) {
	if req.Subject == "" || req.Audience == "" {
		return "", nil, errors.New("auth: a token needs a subject and an audience")
	}
	if req.Lifetime == 0 {
		req.Lifetime = s.opts.DefaultLifetime
	}
	if req.Lifetime < time.Second || req.Lifetime > s.opts.MaxLifetime {
		return "", nil, fmt.Errorf("auth: lifetime %s is not between a second and %s", req.Lifetime, s.opts.MaxLifetime)
	}
	switch req.OrgScope {
	case "":
		req.OrgScope = OrgScopeSelf
	case OrgScopeSelf, OrgScopeSubtree:
		if req.OrgID == "" {
			return "", nil, errors.New("auth: an org scope needs an org")
		}
	default:
		return "", nil, fmt.Errorf("auth: unknown org scope %q", req.OrgScope)
	}
	if req.OrgID != "" {
		id, err := CanonicalOrgID(req.OrgID)
		if err != nil {
			return "", nil, fmt.Errorf("auth: org %q is not a UUID", req.OrgID)
		}
		req.OrgID = id
	}
	for name := range req.Extra {
		if slices.Contains(knownClaims, name) {
			return "", nil, fmt.Errorf("auth: claim %q is set by the signer", name)
		}
	}

	var id [16]byte
	_, _ = rand.Read(id[:]) // never fails (crypto/rand)
	now := s.opts.Now().Truncate(time.Second)
	p := &Principal{
		Subject:   req.Subject,
		Actor:     req.Actor,
		OrgID:     req.OrgID,
		OrgScope:  req.OrgScope,
		Perms:     append([]string{}, req.Perms...),
		JTI:       base64.RawURLEncoding.EncodeToString(id[:]),
		Issuer:    s.opts.Issuer,
		Audience:  []string{req.Audience},
		IssuedAt:  now,
		ExpiresAt: now.Add(req.Lifetime.Truncate(time.Second)),
		Extra:     maps.Clone(req.Extra),
	}

	claims := jwt.MapClaims{}
	maps.Copy(claims, req.Extra)
	claims["iss"] = p.Issuer
	claims["aud"] = req.Audience
	claims["sub"] = p.Subject
	claims["jti"] = p.JTI
	claims["iat"] = p.IssuedAt.Unix()
	claims["exp"] = p.ExpiresAt.Unix()
	claims["perms"] = p.Perms // [] and not absent: the token grants nothing
	if p.OrgID != "" {
		claims["org"] = p.OrgID
		claims["org_scope"] = string(p.OrgScope)
	}
	if p.Actor != "" {
		claims["act"] = map[string]any{"sub": p.Actor}
	}

	key := s.opts.Keys.signingKey()
	alg, err := algorithmOf(key.Private.Public())
	if err != nil {
		return "", nil, err
	}
	token := jwt.NewWithClaims(jwt.GetSigningMethod(alg), claims)
	token.Header["kid"] = key.ID
	signed, err := token.SignedString(key.Private)
	if err != nil {
		return "", nil, err
	}
	return signed, p, nil
}
