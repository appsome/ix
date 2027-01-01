// Command token is a helper for development: an issuer of tokens to try the
// /v2 routes of the reference api with. It makes a new key at every start,
// serves the public half of it, and signs a token for whoever asks, with any
// subject, org and permissions.
//
// That is the opposite of safe, so it listens on 127.0.0.1 only and refuses to
// start when ENV is production. A real issuer signs what it has checked.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/appsome/ix/runtime/auth"
)

func main() {
	port := flag.String("port", "8089", "port on 127.0.0.1 to serve the keys and the tokens on")
	audience := flag.String("audience", "reference", "the service the tokens are for (its AUTH_AUDIENCE)")
	flag.Parse()
	if strings.EqualFold(os.Getenv("ENV"), "production") {
		log.Fatal("token: this helper signs a token for anybody; it does not run when ENV is production")
	}

	issuer := "http://127.0.0.1:" + *port
	handler, err := newIssuer(issuer, *audience)
	if err != nil {
		log.Fatalf("token: %v", err)
	}
	log.Printf("issuer %s for the audience %q: keys on /jwks.json, tokens on /token?sub=user:1&org=<uuid>&scope=subtree&perms=a,b", issuer, *audience)
	log.Fatal(http.ListenAndServe("127.0.0.1:"+*port, handler))
}

// newIssuer returns the routes of an issuer with a key of its own.
func newIssuer(issuer, audience string) (http.Handler, error) {
	key, err := auth.GenerateEd25519Key()
	if err != nil {
		return nil, err
	}
	keys, err := auth.NewKeySet(key)
	if err != nil {
		return nil, err
	}
	signer, err := auth.NewSigner(auth.SignerOptions{Issuer: issuer, Keys: keys})
	if err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	mux.Handle("GET /jwks.json", keys.Handler())
	mux.HandleFunc("GET /token", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		req := auth.SignRequest{
			Subject:  q.Get("sub"),
			Audience: audience,
			OrgID:    q.Get("org"),
			OrgScope: auth.OrgScope(q.Get("scope")),
		}
		if perms := q.Get("perms"); perms != "" {
			req.Perms = strings.Split(perms, ",")
		}
		token, _, err := signer.Sign(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprintln(w, token)
	})
	return mux, nil
}
