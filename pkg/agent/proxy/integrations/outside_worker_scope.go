package integrations

// WorkerScopeMockChecker is an optional MockMemDb capability reporting whether
// a recording name belongs to the staging's worker-scope set (ServeExactWorker).
// Between tests, consuming a worker-scope recording counts as used (ordering
// subsequent reads so the last answer repeats) rather than deleted.
type WorkerScopeMockChecker interface {
	IsWorkerScopeMock(name string) bool
}

// IsWorkerScopeMock reports whether name is a worker-scope recording on db.
func IsWorkerScopeMock(db MockMemDb, name string) bool {
	if name == "" {
		return false
	}
	if w, ok := db.(WorkerScopeMockChecker); ok {
		return w.IsWorkerScopeMock(name)
	}
	return false
}

// SkippedWorkerMockChecker is an optional MockMemDb capability reporting
// whether a recording name belongs to a skipped test placed in worker scope
// (ServeExactWorkerSkipped) so outside-of-test writes never consume it.
type SkippedWorkerMockChecker interface {
	IsSkippedWorkerMock(name string) bool
}

// IsSkippedWorkerMock reports whether name is a skipped-test worker-scope
// recording on db.
func IsSkippedWorkerMock(db MockMemDb, name string) bool {
	if name == "" {
		return false
	}
	if s, ok := db.(SkippedWorkerMockChecker); ok {
		return s.IsSkippedWorkerMock(name)
	}
	return false
}

// OutsidePoolUsedChecker is an optional MockMemDb capability reporting whether
// a recording name has already been used outside tests in the current staging.
type OutsidePoolUsedChecker interface {
	IsOutsidePoolUsed(name string) bool
}

// IsOutsidePoolUsed reports whether name has already been consumed through a
// keeping door outside tests on db.
func IsOutsidePoolUsed(db MockMemDb, name string) bool {
	if name == "" {
		return false
	}
	if u, ok := db.(OutsidePoolUsedChecker); ok {
		return u.IsOutsidePoolUsed(name)
	}
	return false
}
