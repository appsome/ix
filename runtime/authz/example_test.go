package authz_test

import (
	"context"
	"fmt"

	"github.com/appsome/ix/runtime/authz"
)

// The example of this file is the Go of docs/migrating.md: a test of the
// repository checks that the guide has it as it is here.

// With a tree, a role granted in a domain counts in the domains below it.
func ExampleWithAncestors() {
	ctx := context.Background()
	tree := &authz.Tree{}
	// The parent of every domain: load it at the start and after every change.
	_ = tree.Replace(map[string]string{"north": "acme", "south": "acme"})

	svc, _ := authz.NewInMemoryServiceForTesting(authz.WithAncestors(tree.Ancestors))
	_, _ = svc.AddPolicy(ctx, authz.PolicyRow{Subject: "viewer", Domain: "*", Resource: "/widgets", Action: "GET"})
	_, _ = svc.AddGroupingPolicy(ctx, authz.GroupingRow{User: "user:1", Role: "viewer", Domain: "acme"})
	_, _ = svc.AddGroupingPolicy(ctx, authz.GroupingRow{User: "user:2", Role: "viewer", Domain: authz.ExactDomain("acme")})
	_, _ = svc.AddGroupingPolicy(ctx, authz.GroupingRow{User: "user:3", Role: "viewer", Domain: "north"})

	for _, user := range []authz.Subject{"user:1", "user:2", "user:3"} {
		own, _ := svc.Enforce(ctx, user, "acme", "/widgets", "GET")
		below, _ := svc.Enforce(ctx, user, "north", "/widgets", "GET")
		fmt.Println(user, own, below)
	}
	// Output:
	// user:1 true true
	// user:2 true false
	// user:3 false true
}
