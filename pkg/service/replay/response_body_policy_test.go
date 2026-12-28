package replay

import (
	"context"
	"io"
	"testing"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
)

type stubResponseBodyPolicyHook struct {
	policy ResponseBodyPolicy
}

func (s stubResponseBodyPolicyHook) ResponseBodyPolicy(context.Context, *models.TestCase) ResponseBodyPolicy {
	return s.policy
}

func TestResponseBodyPolicyAliasAndContract(t *testing.T) {
	var zero ResponseBodyPolicy
	checkAlias := func(p pkg.ResponseBodyPolicy) pkg.ResponseBodyPolicy { return p }
	pkgZero := checkAlias(zero)
	if pkgZero.RequireFullBody || pkgZero.WrapBodyReader != nil {
		t.Fatalf("zero ResponseBodyPolicy = %+v, want false and nil", pkgZero)
	}

	called := false
	hook := stubResponseBodyPolicyHook{
		policy: ResponseBodyPolicy{
			RequireFullBody: true,
			WrapBodyReader: func(_ context.Context, _ string, r io.Reader) (io.Reader, func() error) {
				called = true
				return r, func() error { return nil }
			},
		},
	}

	var iface ResponseBodyPolicyHook = hook
	got := iface.ResponseBodyPolicy(context.Background(), &models.TestCase{Name: "tc-1"})
	if !got.RequireFullBody || got.WrapBodyReader == nil {
		t.Fatalf("policy = %+v, want RequireFullBody=true and non-nil WrapBodyReader", got)
	}
	_, finalize := got.WrapBodyReader(context.Background(), "text/plain", nil)
	if !called {
		t.Fatal("WrapBodyReader was not invoked")
	}
	if err := finalize(); err != nil {
		t.Fatalf("finalize: %v", err)
	}
}
