package replay

import (
	"context"
	"reflect"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// TestReplayerWithTestSetSessionCarriesEnvRewrites verifies that
// Replayer.withTestSetSession propagates SetEnvRewrites onto the session ctx
// and leaves it nil when unset.
func TestReplayerWithTestSetSessionCarriesEnvRewrites(t *testing.T) {
	t.Parallel()
	r := &Replayer{setSessionRun: "run-1"}

	ctxNone := r.withTestSetSession(context.Background(), "test-set-0")
	if got := models.EnvRewritesOf(ctxNone); got != nil {
		t.Fatalf("without SetEnvRewrites: ctx carried %v, want nil", got)
	}
	if sess := models.TestSetSessionOf(ctxNone); sess.Run != "run-1" || sess.Set != "test-set-0" {
		t.Fatalf("session = %+v, want {Run:run-1 Set:test-set-0}", sess)
	}

	rw := []models.EnvRewrite{{Key: "CLOUD_VPC", Recorded: "vpc-prod", Replayed: "vpc-replay"}}
	r.SetEnvRewrites(rw)
	ctxWith := r.withTestSetSession(context.Background(), "test-set-0")
	if got := models.EnvRewritesOf(ctxWith); !reflect.DeepEqual(got, rw) {
		t.Fatalf("with SetEnvRewrites: ctx carried %v, want %v", got, rw)
	}

	r.SetEnvRewrites(nil)
	ctxCleared := r.withTestSetSession(context.Background(), "test-set-0")
	if got := models.EnvRewritesOf(ctxCleared); got != nil {
		t.Fatalf("after SetEnvRewrites(nil): ctx carried %v, want nil", got)
	}
}
