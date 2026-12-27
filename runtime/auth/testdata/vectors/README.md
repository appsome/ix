# Token vectors

Tokens with the answer a verifier must give, for every implementation of the
internal-token contract. `jwks.json` is the key set of the issuer.
`vectors.json` has the configuration of the verifier (`issuer`, `audience`,
`now` in Unix seconds; leeway 5 s, longest lifetime 120 s, `org` and `org_scope`
required) and the tokens. `want` is `ok` with the expected `principal`,
`invalid`, or `missing`.

The key is derived from a constant in `vectors_test.go`. It signs nothing but
these files. Regenerate them with

    go test ./auth -run TestVectors -update
