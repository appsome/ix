package auth_test

import (
	"context"
	"fmt"

	"github.com/appsome/ix/runtime/auth"
)

// The example of this file is the Go of docs/migrating.md: a test of the
// repository checks that the guide has it as it is here.

// One service signs a token for a call, and the service it calls verifies it.
func ExampleSigner() {
	// The caller: a key, a signer, and the public half of the key for others.
	key, _ := auth.GenerateEd25519Key()
	keys, _ := auth.NewKeySet(key) // serve keys.Handler() on a URL
	signer, _ := auth.NewSigner(auth.SignerOptions{Issuer: "https://platform.example", Keys: keys})
	token, _, _ := signer.Sign(auth.SignRequest{
		Subject:  "svc:platform",
		Audience: "billing", // the one service that accepts the token
		Perms:    []string{"billing.tenant.manage"},
	})

	// The service that is called trusts one issuer, and names itself as the
	// audience. In a deployment JWKSURL is the URL of the keys; here they are
	// handed over, as a test does.
	verifier, _ := auth.NewJWKSVerifier(auth.JWKSVerifierOptions{
		Issuer:   "https://platform.example",
		Audience: "billing",
		Keys:     keys,
	})
	p, err := verifier.Verify(context.Background(), token)
	fmt.Println(p.Subject, p.IsService(), p.HasPerm("billing.tenant.manage"), err)
	// Output: svc:platform true true <nil>
}
