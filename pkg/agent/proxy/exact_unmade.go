package proxy

import (
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// UnmadeWriteBefore implements integrations.UnmadeWriteReader: the first of
// the open test's own recordings of mk's kind that has not answered, that
// gates says is a write that can change what mk reads (the parser's: a
// write elsewhere holds no read), and whose reply was recorded at or before
// mk was sent (ResTimestampMock <= mk.ReqTimestampMock): an overlapping
// write, or one with no reply timestamp, never holds a read. For one of the
// test's own recordings, this view's copy, that has not answered, it is also
// filed before mk in recorded order. For any other recording (another
// test's, the background's, the start-up window's, one the test shares with
// the tests beside it at record: exactView.cand), the write's request time
// is also strictly before mk's: every answer step is held to the writes of
// the open test the replay has not made, whoever recorded the answer. The
// writes are the test's own only: a shared recording is required of no test,
// and none is a write the test must make. A copy of one of the test's own
// that an earlier view served says none: its claim is refused, and the
// parser reads this view's copy again.
func (m *MockManager) UnmadeWriteBefore(mk *models.Mock, gates func(*models.Mock) bool) (*models.Mock, bool) {
	v := m.exactView()
	if v == nil || v.test == "" || mk == nil || gates == nil {
		return nil, false
	}
	i, own := v.index[mk.Name]
	own = own && !v.isCand(i)
	if own && mk.TestModeInfo.ServedIn != v.gen {
		return nil, false
	}
	at := mk.Spec.ReqTimestampMock
	if at.IsZero() {
		return nil, false
	}
	v.mu.Lock()
	if own && v.consumed[i] {
		v.mu.Unlock()
		return nil, false
	}
	var unmade []*models.Mock
	for j, w := range v.owned {
		if own && j >= i {
			break
		}
		if v.isCand(j) || v.consumed[j] || w.Kind != mk.Kind {
			continue
		}
		if w.Spec.ResTimestampMock.IsZero() || w.Spec.ResTimestampMock.After(at) {
			continue
		}
		if !own && !w.Spec.ReqTimestampMock.Before(at) {
			continue
		}
		unmade = append(unmade, w)
	}
	v.mu.Unlock()
	for _, w := range unmade {
		if gates(w) {
			return w, true
		}
	}
	return nil, false
}

// Made implements integrations.UnmadeWriteReader: whether the replay has
// made mk's call. One of the open test's own recordings (not one it shares)
// has when it answered in the view in force, this attempt of the test: an
// earlier attempt's answer made nothing the retry has made. Any other
// recording of the staged set has when a call of the set consumed it
// (consumedInSet): an earlier test's, the background's, the start-up
// window's, a shared one.
func (m *MockManager) Made(mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	if v := m.exactView(); v != nil && v.test != "" {
		if i, own := v.index[mk.Name]; own && !v.isCand(i) {
			v.mu.Lock()
			defer v.mu.Unlock()
			return v.consumed[i]
		}
	}
	return m.consumedInSet(mk.Name)
}

var _ integrations.UnmadeWriteReader = (*MockManager)(nil)

// UnmadeWriteBefore is the manager's (integrations.UnmadeWriteReader) while
// the staging is still h's call's: a write of another staging's test says
// nothing of what this call's test has made.
func (h *heldScope) UnmadeWriteBefore(mk *models.Mock, gates func(*models.Mock) bool) (*models.Mock, bool) {
	w, ok := h.MockManager.UnmadeWriteBefore(mk, gates)
	if h.moved() {
		return nil, false
	}
	return w, ok
}

// UnmadeWriteBefore forwards the store's unmade write before mk
// (integrations.UnmadeWriteReader), none when it keeps no such reader, so a
// parser on a scoped view answers a read before a write the replay has not
// made as it would on the bare manager.
func (s *scopedMockDb) UnmadeWriteBefore(mk *models.Mock, gates func(*models.Mock) bool) (*models.Mock, bool) {
	if ur, ok := s.MockMemDb.(integrations.UnmadeWriteReader); ok {
		return ur.UnmadeWriteBefore(mk, gates)
	}
	return nil, false
}

// Made forwards the store's (integrations.UnmadeWriteReader); false when it
// keeps no such reader, which then says no write is unmade either.
func (s *scopedMockDb) Made(mk *models.Mock) bool {
	if ur, ok := s.MockMemDb.(integrations.UnmadeWriteReader); ok {
		return ur.Made(mk)
	}
	return false
}

var _ integrations.UnmadeWriteReader = (*scopedMockDb)(nil)

// StandIn implements integrations.OwnRecordingStandIn: mk, the copy of one
// of the open test's own recordings that this view served, is filed as one
// a read answered from before an unmade write stood in for (exactView.stood).
// A copy an earlier view served (a previous attempt's, or a test's that
// ended: the view in force is another), and any other recording (another
// test's, the background's, a shared one), file nothing. One that answered
// already, or that a call takes after, is settled as answered by that call
// (standInsLocked).
//
// It reports whether a read already stood in for mk and no call has taken it
// since (again): the read is one call more than the test recorded. Filed and
// told under one lock, so of two reads made at once only one stands in.
func (m *MockManager) StandIn(mk *models.Mock) (again bool) {
	v := m.exactView()
	if v == nil || mk == nil {
		return false
	}
	i, own := v.index[mk.Name]
	if !own || v.isCand(i) || mk.TestModeInfo.ServedIn != v.gen {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stood == nil {
		v.stood = make([]bool, len(v.owned))
	}
	again = v.stood[i] && !v.consumed[i]
	v.stood[i] = true
	return again
}

var _ integrations.OwnRecordingStandIn = (*MockManager)(nil)

// standInsLocked, with v.mu held as v closes, files as answered each of its
// test's own recordings a read stood in for (StandIn) that no call took
// after, in recorded order after those that answered: the read was the
// recording's call, made before a write the recording followed. It returns
// them, for the manager to flag as used (noteExactStoodIn).
func (v *exactView) standInsLocked() []*models.Mock {
	var out []*models.Mock
	for i, stood := range v.stood {
		if stood && !v.consumed[i] {
			v.consumed[i] = true
			v.order = append(v.order, i)
			out = append(out, v.owned[i])
		}
	}
	if len(out) > 0 {
		v.ownedRev.Add(1)
	}
	return out
}

// noteExactStoodIn flags owned, a recording of a test that ended with a read
// having stood in for it and no call having taken it (standInsLocked), as
// used: the test's mock accounting counts it as the call it recorded. It
// answered nothing: nothing it learned is flagged (no noise, variables or
// binds), and it is no call of the set answered earlier (noteAnswered).
func (m *MockManager) noteExactStoodIn(owned *models.Mock) {
	if err := m.flagMockAsUsed(exactUsedState(owned), 0); err != nil && m.logger != nil {
		m.logger.Error("failed to flag mock as used", zap.Error(err))
	}
}

// StandIn forwards to the store's (integrations.OwnRecordingStandIn), when
// it keeps one.
func (s *scopedMockDb) StandIn(mk *models.Mock) bool {
	if si, ok := s.MockMemDb.(integrations.OwnRecordingStandIn); ok {
		return si.StandIn(mk)
	}
	return false
}

var _ integrations.OwnRecordingStandIn = (*scopedMockDb)(nil)

// AtViewEnd implements integrations.ViewEnd: f runs once, without the view's
// lock, when the view in force now ends (endLocked): as the next view is
// installed (installExactWith) or the manager closes (endExactView). False
// when no view is in force (exact serving off) or it has ended already: a
// view that ended between the caller's answer and this call keeps nothing.
func (m *MockManager) AtViewEnd(f func()) bool {
	v := m.exactView()
	if v == nil {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.ended {
		return false
	}
	v.atEnd = append(v.atEnd, f)
	return true
}

var _ integrations.ViewEnd = (*MockManager)(nil)

// endLocked, with v.mu held, ends v: it returns what parsers kept for v
// alone to forget (AtViewEnd), each once, for the caller to run once it
// holds no lock.
func (v *exactView) endLocked() []func() {
	v.ended = true
	ends := v.atEnd
	v.atEnd = nil
	return ends
}

// endExactView ends the view in force as the manager closes (Close): no
// view replaces it, so what parsers kept for it alone is forgotten here.
func (m *MockManager) endExactView() {
	v := m.exactView()
	if v == nil {
		return
	}
	v.mu.Lock()
	ends := v.endLocked()
	v.mu.Unlock()
	for _, f := range ends {
		f()
	}
}

// AtViewEnd is the manager's (integrations.ViewEnd) while the staging is
// still h's call's: a callback for a moved staging keeps nothing on the
// next staging's view.
func (h *heldScope) AtViewEnd(f func()) bool {
	if h.moved() {
		return false
	}
	return h.MockManager.AtViewEnd(f)
}

var _ integrations.ViewEnd = (*heldScope)(nil)

// AtViewEnd forwards to the store's (integrations.ViewEnd); false when it
// keeps none: the caller then keeps nothing for the view.
func (s *scopedMockDb) AtViewEnd(f func()) bool {
	if ve, ok := s.MockMemDb.(integrations.ViewEnd); ok {
		return ve.AtViewEnd(f)
	}
	return false
}

var _ integrations.ViewEnd = (*scopedMockDb)(nil)
