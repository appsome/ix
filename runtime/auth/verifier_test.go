package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestLegacyVerifier(t *testing.T) {
	t.Parallel()
	ts := NewTokenService("secret")
	v := LegacyVerifier(ts)
	issue := func(ts *TokenService, c Claims) string {
		t.Helper()
		s, _, err := ts.IssueAccessToken(c)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	p, err := v.Verify(context.Background(), issue(ts, Claims{
		UserID: 42, ActorID: 7, Email: "a@example.com", Role: RoleAdmin, PartyID: "ACME", CountryCode: "PL",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if p.Subject != "user:42" || p.Actor != "user:7" || p.OrgID != "ACME" || p.OrgScope != OrgScopeSelf || len(p.Perms) != 0 {
		t.Errorf("principal = %+v", p)
	}
	if p.Extra["role"] != "ADMIN" || p.Extra["email"] != "a@example.com" || p.Extra["country_code"] != "PL" {
		t.Errorf("extra = %v", p.Extra)
	}
	if p.IssuedAt.IsZero() || !p.ExpiresAt.After(p.IssuedAt) {
		t.Errorf("times = %v, %v", p.IssuedAt, p.ExpiresAt)
	}

	refresh, err := ts.IssueRefreshToken(42)
	if err != nil {
		t.Fatal(err)
	}
	expired := &TokenService{Secret: "secret", AccessDuration: -time.Minute}
	for name, token := range map[string]string{
		"other secret": issue(NewTokenService("other"), Claims{UserID: 1}),
		"expired":      issue(expired, Claims{UserID: 1}),
		"refresh":      refresh,
		"scoped":       issue(ts, Claims{UserID: 1, Scope: "order:42"}),
		"garbage":      "x.y.z",
	} {
		if _, err := v.Verify(context.Background(), token); !errors.Is(err, ErrInvalidToken) || errors.Is(err, ErrTokenExpired) != (name == "expired") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := v.Verify(context.Background(), ""); !errors.Is(err, ErrMissingToken) {
		t.Errorf("empty: err = %v", err)
	}
}

type fakeVerifier struct {
	p   *Principal
	err error
}

func (f fakeVerifier) Verify(context.Context, string) (*Principal, error) { return f.p, f.err }

func TestChain(t *testing.T) {
	t.Parallel()
	first, second := fakeVerifier{p: &Principal{Subject: "1"}}, fakeVerifier{p: &Principal{Subject: "2"}}
	invalid, down := fakeVerifier{err: invalidToken("x")}, fakeVerifier{err: ErrKeysUnavailable}

	for name, c := range map[string]struct {
		vs      []Verifier
		subject string
		err     error
	}{
		"first success wins":           {[]Verifier{invalid, first, second}, "1", nil},
		"success after an outage":      {[]Verifier{down, second}, "2", nil},
		"all invalid":                  {[]Verifier{invalid, invalid}, "", ErrInvalidToken},
		"outage wins, outage first":    {[]Verifier{down, invalid}, "", ErrKeysUnavailable},
		"outage wins, outage last":     {[]Verifier{invalid, down}, "", ErrKeysUnavailable},
		"no verifiers refuse anything": {nil, "", ErrInvalidToken},
	} {
		p, err := Chain(c.vs...).Verify(context.Background(), "token")
		if !errors.Is(err, c.err) || (c.err == nil && p.Subject != c.subject) {
			t.Errorf("%s: %+v, %v", name, p, err)
		}
	}
	if _, err := Chain(first).Verify(context.Background(), ""); !errors.Is(err, ErrMissingToken) {
		t.Errorf("empty: %v", err)
	}
}
