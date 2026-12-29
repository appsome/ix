package authtest

import (
	"context"
	"errors"
	"testing"

	"github.com/appsome/ix/runtime/auth"
)

func TestPlatform(t *testing.T) {
	t.Parallel()
	const org = "6f1c2d3e-4a5b-4c6d-8e7f-0123456789ab"
	p := NewPlatform(t, "platform")
	v := p.Verifier(t, "orders")

	user, err := v.Verify(context.Background(), p.UserToken(t, "orders", "user:1", org, "order.read"))
	if err != nil {
		t.Fatal(err)
	}
	if user.Subject != "user:1" || user.OrgID != org || !user.HasPerm("order.read") || user.IsService() {
		t.Errorf("user = %+v", user)
	}
	service, err := v.Verify(context.Background(), p.ServiceToken(t, "orders", "billing"))
	if err != nil {
		t.Fatal(err)
	}
	if service.Subject != "svc:billing" || !service.IsService() {
		t.Errorf("service = %+v", service)
	}
	for name, token := range map[string]string{
		"other audience": p.ServiceToken(t, "invoices", "billing"),
		"other platform": NewPlatform(t, "platform").ServiceToken(t, "orders", "billing"),
	} {
		if _, err := v.Verify(context.Background(), token); !errors.Is(err, auth.ErrInvalidToken) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
