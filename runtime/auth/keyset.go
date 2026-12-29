package auth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// SigningKey is a private key and the id its public half is published under.
type SigningKey struct {
	// ID is the key id. Empty is derived from the public key, so every replica
	// that loads the same key uses the same id.
	ID string
	// Private is an ed25519.PrivateKey, an *ecdsa.PrivateKey on P-256 or an
	// *rsa.PrivateKey of at least 2048 bits. The type decides the algorithm.
	Private crypto.Signer
}

// GenerateEd25519Key makes a new key.
func GenerateEd25519Key() (SigningKey, error) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return SigningKey{}, err
	}
	key, _, err := checkSigningKey(SigningKey{Private: private})
	return key, err
}

// ParsePrivateKeyPEM reads a PKCS#8 private key ("BEGIN PRIVATE KEY").
func ParsePrivateKeyPEM(data []byte) (SigningKey, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return SigningKey{}, errors.New("auth: no PKCS#8 private key in the PEM data")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return SigningKey{}, fmt.Errorf("auth: private key: %w", err)
	}
	private, ok := parsed.(crypto.Signer)
	if !ok {
		return SigningKey{}, fmt.Errorf("auth: a %T cannot sign", parsed)
	}
	key, _, err := checkSigningKey(SigningKey{Private: private})
	return key, err
}

// checkSigningKey fills in the id and returns the public half.
func checkSigningKey(key SigningKey) (SigningKey, publishedKey, error) {
	switch k := key.Private.(type) {
	case ed25519.PrivateKey:
		if len(k) != ed25519.PrivateKeySize {
			return key, publishedKey{}, errors.New("auth: malformed Ed25519 private key")
		}
	case *ecdsa.PrivateKey:
		if k == nil {
			return key, publishedKey{}, errors.New("auth: no private key")
		}
	case *rsa.PrivateKey:
		if k == nil {
			return key, publishedKey{}, errors.New("auth: no private key")
		}
	default:
		return key, publishedKey{}, fmt.Errorf("auth: cannot sign with a %T", key.Private)
	}
	pub, err := newPublishedKey(key.ID, key.Private.Public())
	key.ID = pub.id
	return key, pub, err
}

type publishedKey struct {
	id string
	publicKey
}

func newPublishedKey(id string, key crypto.PublicKey) (publishedKey, error) {
	alg, err := algorithmOf(key)
	if err != nil {
		return publishedKey{}, err
	}
	if id == "" {
		der, err := x509.MarshalPKIXPublicKey(key)
		if err != nil {
			return publishedKey{}, err
		}
		sum := sha256.Sum256(der)
		id = hex.EncodeToString(sum[:8])
	}
	return publishedKey{id: id, publicKey: publicKey{key: key, alg: alg}}, nil
}

// KeySet holds the key a Signer signs with and publishes the public half of it,
// next to the keys that were or will be used. It is a KeyProvider, so a verifier
// in the same process needs no request.
//
// To rotate without refusing a token: Publish the next key, wait until every
// verifier has refreshed its key set, Rotate to it, and Retire the old one when
// the last token it signed has expired. Verifiers may cache a key set for
// minutes, so a key that signs before it was published is refused for as long.
type KeySet struct {
	mu        sync.RWMutex
	active    SigningKey
	published []publishedKey
	body      []byte // the key set document
	etag      string
}

// NewKeySet creates a key set that signs with active and also publishes the
// others, with ids derived from the keys.
func NewKeySet(active SigningKey, others ...crypto.PublicKey) (*KeySet, error) {
	ks := &KeySet{}
	if err := ks.Rotate(active); err != nil {
		return nil, err
	}
	for _, key := range others {
		if err := ks.Publish(key); err != nil {
			return nil, err
		}
	}
	return ks, nil
}

// Publish adds a public key to the document without signing with it. Its id is
// derived from the key, as is that of a SigningKey without one.
func (ks *KeySet) Publish(key crypto.PublicKey) error {
	pub, err := newPublishedKey("", key)
	if err != nil {
		return err
	}
	ks.mu.Lock()
	defer ks.mu.Unlock()
	return ks.add(pub)
}

// Rotate signs with next from now on. The key it replaces stays published.
func (ks *KeySet) Rotate(next SigningKey) error {
	next, pub, err := checkSigningKey(next)
	if err != nil {
		return err
	}
	ks.mu.Lock()
	defer ks.mu.Unlock()
	if err := ks.add(pub); err != nil {
		return err
	}
	ks.active = next
	return nil
}

// Retire stops publishing the key, so tokens it signed are refused once the
// verifiers refresh. The key that signs cannot be retired, and a kid that is not
// published is an error.
func (ks *KeySet) Retire(kid string) error {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	if kid == ks.active.ID {
		return errors.New("auth: the active key cannot be retired")
	}
	kept := slices.DeleteFunc(slices.Clone(ks.published), func(k publishedKey) bool { return k.id == kid })
	if len(kept) == len(ks.published) {
		return fmt.Errorf("auth: no key with the id %q is published", kid)
	}
	return ks.publish(kept)
}

// add publishes pub if it is not already. The caller holds mu.
func (ks *KeySet) add(pub publishedKey) error {
	for _, k := range ks.published {
		if k.id != pub.id {
			continue
		}
		if equal, ok := k.key.(interface{ Equal(crypto.PublicKey) bool }); ok && equal.Equal(pub.key) {
			return nil
		}
		return fmt.Errorf("auth: key id %q is used by another key", pub.id)
	}
	return ks.publish(append(slices.Clone(ks.published), pub))
}

// publish renders the document for keys. The caller holds mu.
func (ks *KeySet) publish(keys []publishedKey) error {
	set := jose.JSONWebKeySet{Keys: make([]jose.JSONWebKey, 0, len(keys))}
	for _, k := range keys {
		set.Keys = append(set.Keys, jose.JSONWebKey{Key: k.key, KeyID: k.id, Algorithm: k.alg, Use: "sig"})
	}
	body, err := json.Marshal(set)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(body)
	ks.published, ks.body, ks.etag = keys, body, `"`+hex.EncodeToString(sum[:16])+`"`
	return nil
}

// Key implements KeyProvider.
func (ks *KeySet) Key(_ context.Context, kid string) (crypto.PublicKey, string, error) {
	ks.mu.RLock()
	defer ks.mu.RUnlock()
	for _, k := range ks.published {
		if k.id == kid {
			return k.key, k.alg, nil
		}
	}
	return nil, "", ErrUnknownKey
}

func (ks *KeySet) signingKey() SigningKey {
	ks.mu.RLock()
	defer ks.mu.RUnlock()
	return ks.active
}

// Handler serves the public keys as a JWK set (RFC 7517).
func (ks *KeySet) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ks.mu.RLock()
		body, etag := ks.body, ks.etag
		ks.mu.RUnlock()
		w.Header().Set("Content-Type", "application/jwk-set+json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Header().Set("ETag", etag)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	})
}
