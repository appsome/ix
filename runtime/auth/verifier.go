package auth

import (
	"context"
	"errors"
	"fmt"
	"strconv"
)

// ErrInvalidToken and ErrTokenExpired (auth.go) complete this set.
var (
	// ErrMissingToken is returned for an empty token.
	ErrMissingToken = errors.New("auth: missing token")
	// ErrKeysUnavailable is returned while the keys that sign the tokens cannot
	// be loaded: the token was not judged, so the caller may try again.
	ErrKeysUnavailable = errors.New("auth: keys unavailable")
)

// Verifier turns a bearer token into the principal it stands for. An error is
// ErrMissingToken, or wraps ErrInvalidToken (and ErrTokenExpired, when the token
// has expired) or ErrKeysUnavailable. Its text
// names the check that failed: it is for the log, not for the caller.
type Verifier interface {
	Verify(ctx context.Context, token string) (*Principal, error)
}

type legacyVerifier struct{ tokens *TokenService }

// LegacyVerifier verifies the HS256 access tokens of ts and describes them as
// principals: the subject is "user:<UserID>", the org is PartyID, and the role,
// email and country code are in Extra. Such a token has no permissions.
//
// A token with a Scope is refused. It stands for one object and not for the
// user (see Claims), which a Principal cannot say; code that serves scoped
// tokens keeps using ValidateToken.
func LegacyVerifier(ts *TokenService) Verifier { return legacyVerifier{tokens: ts} }

func (v legacyVerifier) Verify(_ context.Context, token string) (*Principal, error) {
	if token == "" {
		return nil, ErrMissingToken
	}
	claims, err := v.tokens.ValidateToken(token)
	if err != nil {
		if errors.Is(err, ErrInvalidToken) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	if claims.UserID == 0 {
		// a refresh token has registered claims only and parses as user 0
		return nil, invalidToken("no user id")
	}
	if claims.Scope != "" {
		return nil, invalidToken("token is scoped to one object")
	}

	p := &Principal{
		Subject:  userPrefix + strconv.FormatInt(claims.UserID, 10),
		OrgID:    claims.PartyID,
		OrgScope: OrgScopeSelf,
		JTI:      claims.ID,
		Issuer:   claims.Issuer,
		Audience: claims.Audience,
		Extra:    map[string]any{"role": string(claims.Role), "email": claims.Email},
	}
	if claims.ActorID != 0 {
		p.Actor = userPrefix + strconv.FormatInt(claims.ActorID, 10)
	}
	if claims.CountryCode != "" {
		p.Extra["country_code"] = claims.CountryCode
	}
	if claims.IssuedAt != nil {
		p.IssuedAt = claims.IssuedAt.Time
	}
	if claims.ExpiresAt != nil {
		p.ExpiresAt = claims.ExpiresAt.Time
	}
	return p, nil
}

type chain []Verifier

// Chain tries each verifier in order and returns the first success. When all of
// them refuse and one could not load its keys, the error is that one's
// ErrKeysUnavailable: the token may have been meant for it.
func Chain(vs ...Verifier) Verifier { return chain(vs) }

func (c chain) Verify(ctx context.Context, token string) (*Principal, error) {
	if token == "" {
		return nil, ErrMissingToken
	}
	var refused, unavailable error
	for _, v := range c {
		p, err := v.Verify(ctx, token)
		if err == nil {
			return p, nil
		}
		if errors.Is(err, ErrKeysUnavailable) {
			unavailable = err
		} else {
			refused = errors.Join(refused, err)
		}
	}
	if unavailable != nil {
		return nil, unavailable
	}
	if refused == nil {
		return nil, invalidToken("no verifier")
	}
	return nil, refused
}

func invalidToken(reason string) error {
	return fmt.Errorf("%w: %s", ErrInvalidToken, reason)
}
