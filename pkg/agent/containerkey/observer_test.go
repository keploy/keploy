package containerkey

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/docker/go-connections/nat"
)

func TestDockerEntriesIdentityAndLookupParity(t *testing.T) {
	f := newFakeDocker()
	cA := running("ghcr.io/acme/api:v1", "sha256:aaaa", []string{"172.18.0.2"}, nat.PortMap{
		"8080/tcp": published("0.0.0.0", "8080"),
	})
	cA.Name = "/api"
	f.set("cid-a", cA)

	cB := running("docker.io/library/postgres:16", "sha256:bbbb", []string{"172.18.0.3"}, nil)
	cB.Name = "/db"
	f.set("cid-b", cB)

	r, applied := newIndex(f, "172.18.0.1")
	t.Cleanup(func() { stopIndex(r) })
	k := NewKeyer(r)

	if got := k.DockerEntries(); got != nil {
		t.Fatalf("DockerEntries before Watch = %+v, want nil", got)
	}

	r.Watch(context.Background(), nil)
	for range 2 {
		<-applied
	}

	entries := k.DockerEntries()
	if len(entries) != 2 {
		t.Fatalf("len(DockerEntries) = %d, want 2: %+v", len(entries), entries)
	}
	if entries[0].ID != "cid-a" || entries[1].ID != "cid-b" {
		t.Fatalf("entries order = [%s, %s], want sorted [cid-a, cid-b]", entries[0].ID, entries[1].ID)
	}

	// Verify entry fields match the exact capture Lookup identity.
	gotC, ok, err := r.Lookup(netip.MustParseAddrPort("172.18.0.2:8080"))
	if err != nil || !ok {
		t.Fatalf("Lookup(172.18.0.2:8080) = (%+v, %v, %v), want ok", gotC, ok, err)
	}
	if entries[0].Name != "api" || entries[0].Image != gotC.Image || entries[0].Fingerprint == "" || entries[0].Fingerprint != gotC.Fingerprint {
		t.Fatalf("entry[0] = %+v, capture Lookup = %+v", entries[0], gotC)
	}
	wantKey, ok := KeyOf(gotC)
	if !ok {
		t.Fatalf("KeyOf(Lookup) returned ok=false")
	}
	gotKey, ok := entries[0].Key(8080)
	if !ok || gotKey != wantKey {
		t.Fatalf("entry[0].Key(8080) = (%+v, %v), want (%+v, true)", gotKey, ok, wantKey)
	}

	// Verify unread fingerprint yields ok=false from Key().
	if _, ok := (DockerEntry{ID: "x", Image: "postgres:16"}).Key(5432); ok {
		t.Fatal("DockerEntry with empty Fingerprint returned ok=true from Key()")
	}

	// Verify normalized short image form on docker.io/library.
	if entries[1].Name != "db" || entries[1].Image != NormalizeImage("docker.io/library/postgres:16") {
		t.Fatalf("entry[1] = %+v, want normalized postgres:16", entries[1])
	}
}

func TestOnDockerChangeLifecycleAndUnsubscribe(t *testing.T) {
	f := newFakeDocker()
	r, applied := newIndex(f, "172.18.0.1")
	t.Cleanup(func() { stopIndex(r) })
	k := NewKeyer(r)

	ch := make(chan []DockerEntry, 16)
	unsub := k.OnDockerChange(func() {
		// Calling DockerEntries inside callback proves r.mu is not held.
		ch <- k.DockerEntries()
	})
	defer unsub()

	r.Watch(context.Background(), nil)

	// Start container -> callback fires with the new entry.
	c1 := running("nginx:1.25", "sha256:1111", []string{"172.18.0.4"}, nil)
	c1.Name = "/web"
	f.set("cid-web", c1)
	f.msgs <- start("cid-web")
	<-applied

	waitForEntries(t, ch, func(es []DockerEntry) bool {
		return len(es) == 1 && es[0].ID == "cid-web" && es[0].Name == "web" && es[0].Fingerprint != ""
	})

	// Die container -> callback fires with empty entries.
	f.remove("cid-web")
	f.msgs <- die("cid-web")

	waitForEntries(t, ch, func(es []DockerEntry) bool {
		return len(es) == 0
	})

	// Unsubscribe is idempotent and stops further notifications.
	unsub()
	unsub()
	drainEntries(ch)

	c2 := running("redis:7", "sha256:2222", []string{"172.18.0.5"}, nil)
	c2.Name = "/cache"
	f.set("cid-cache", c2)
	f.msgs <- start("cid-cache")
	<-applied

	select {
	case got := <-ch:
		t.Fatalf("received notification after unsubscribe: %+v", got)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestDockerEntriesAndOnDockerChangeNonDockerResolverAndNil(t *testing.T) {
	k := NewKeyer(newFake())
	if got := k.DockerEntries(); got != nil {
		t.Fatalf("DockerEntries on snapshotIndex = %+v, want nil", got)
	}
	unsub := k.OnDockerChange(func() { t.Fatal("must not fire on non-docker resolver") })
	unsub()
	unsub()

	f := newFakeDocker()
	r, _ := newIndex(f, "172.18.0.1")
	t.Cleanup(func() { stopIndex(r) })
	kDocker := NewKeyer(r)
	unsubNil := kDocker.OnDockerChange(nil)
	unsubNil()
}

func waitForEntries(t *testing.T, ch <-chan []DockerEntry, pred func([]DockerEntry) bool) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	var last []DockerEntry
	for {
		select {
		case es := <-ch:
			last = es
			if pred(es) {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for expected DockerEntries; last=%+v", last)
		}
	}
}

func drainEntries(ch <-chan []DockerEntry) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}
