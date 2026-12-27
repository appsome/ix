package authz

import (
	"context"
	"strconv"
	"strings"

	"github.com/appsome/ix/runtime/auth"
)

type actorKey struct{}

// WithActor names who makes the policy changes done with ctx, for the audit
// log. Requests behind middleware.Authenticate do not need it; command line
// tools and jobs do.
func WithActor(ctx context.Context, subject string) context.Context {
	return context.WithValue(ctx, actorKey{}, subject)
}

// ActorFrom returns the subject given to WithActor, else the effective actor of
// the principal in ctx, else "".
func ActorFrom(ctx context.Context) string {
	if subject, _ := ctx.Value(actorKey{}).(string); subject != "" {
		return subject
	}
	p, _ := auth.PrincipalFrom(ctx)
	return p.EffectiveActor()
}

func numericUserID(subject string) *int64 {
	id, err := strconv.ParseInt(strings.TrimPrefix(subject, "user:"), 10, 64)
	if err != nil {
		return nil
	}
	return &id
}
