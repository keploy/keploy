//go:build !linux

package proxy

func (d *DiskMocks) noteFileWrittenLocked(fileOff, length int64) {}
