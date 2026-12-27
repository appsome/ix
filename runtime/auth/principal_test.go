package auth

import (
	"context"
	"testing"
)

func TestPrincipal(t *testing.T) {
	t.Parallel()
	p := &Principal{Subject: "svc:billing", Perms: []string{"a", "b"}}
	if !p.HasPerm("a") || p.HasPerm("c") {
		t.Error("HasPerm")
	}
	if !p.HasAnyPerm("c", "b") || p.HasAnyPerm("c") || p.HasAnyPerm() {
		t.Error("HasAnyPerm")
	}
	if !p.IsService() || (&Principal{Subject: "user:1"}).IsService() {
		t.Error("IsService")
	}
	if got := p.EffectiveActor(); got != "svc:billing" {
		t.Errorf("EffectiveActor = %q", got)
	}
	p.Actor = "user:7"
	if got := p.EffectiveActor(); got != "user:7" {
		t.Errorf("EffectiveActor = %q", got)
	}

	var none *Principal
	if none.HasPerm("a") || none.HasAnyPerm("a") || none.IsService() || none.EffectiveActor() != "" {
		t.Error("a nil principal must have nothing")
	}
}

func TestPrincipalContext(t *testing.T) {
	t.Parallel()
	if _, ok := PrincipalFrom(context.Background()); ok {
		t.Error("empty context has a principal")
	}
	if _, ok := PrincipalFrom(WithPrincipal(context.Background(), nil)); ok {
		t.Error("a nil principal counts as one")
	}
	p := &Principal{Subject: "user:1"}
	if MustPrincipal(WithPrincipal(context.Background(), p)) != p {
		t.Error("principal lost")
	}
	defer func() {
		if recover() == nil {
			t.Error("MustPrincipal did not panic")
		}
	}()
	MustPrincipal(context.Background())
}
