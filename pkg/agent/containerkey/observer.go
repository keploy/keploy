package containerkey

import (
	"sort"
	"strings"
	"sync"
)

// DockerEntry is a read-only view of a container in the local Docker index,
// carrying the identity fields the capture path already holds.
type DockerEntry struct {
	ID, Name, Image, Fingerprint string
}

// Key returns the capture key for port, or false while Fingerprint is unread.
func (e DockerEntry) Key(port uint16) (Key, bool) {
	return KeyOf(Container{ID: e.ID, Image: e.Image, Port: port, Fingerprint: e.Fingerprint})
}

// DockerEntries returns the containers currently held by k's local Docker
// index, sorted by ID, or nil when k is not backed by a healthy local index.
func (k *Keyer) DockerEntries() []DockerEntry {
	k.mu.Lock()
	r, ok := k.res.(*dockerIndex)
	k.mu.Unlock()
	if !ok {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.cur
	if st == nil || st.err != nil || len(st.images) == 0 {
		return nil
	}
	ids := make([]string, 0, len(st.images))
	for id := range st.images {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]DockerEntry, 0, len(ids))
	for _, id := range ids {
		out = append(out, DockerEntry{
			ID: id, Name: strings.TrimPrefix(st.names[id], "/"),
			Image: st.images[id], Fingerprint: st.fingerprints[id],
		})
	}
	return out
}

// OnDockerChange invokes fn outside index locks whenever k's local Docker
// index changes, returning an idempotent unsubscribe function.
func (k *Keyer) OnDockerChange(fn func()) (unsubscribe func()) {
	k.mu.Lock()
	r, ok := k.res.(*dockerIndex)
	k.mu.Unlock()
	if !ok || fn == nil {
		return func() {}
	}
	ch, done := make(chan struct{}, 1), make(chan struct{})
	r.mu.Lock()
	if r.listeners == nil {
		r.listeners = map[uint64]chan struct{}{}
	}
	r.listenerSeq++
	id := r.listenerSeq
	r.listeners[id] = ch
	r.mu.Unlock()
	go func() {
		for {
			select {
			case <-done:
				return
			case <-ch:
				select {
				case <-done:
					return
				default:
					fn()
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.listeners, id)
			r.mu.Unlock()
			close(done)
		})
	}
}

func (r *dockerIndex) notifyListenersLocked() {
	for _, ch := range r.listeners {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
