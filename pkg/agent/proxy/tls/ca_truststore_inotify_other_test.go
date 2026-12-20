//go:build !windows && !linux

package tls

import "testing"

type trustStoreDirWatch struct{}

func newTrustStoreDirWatch(_ *testing.T, _ string) *trustStoreDirWatch {
	return &trustStoreDirWatch{}
}

func (*trustStoreDirWatch) clear(_ *testing.T) {}

func (*trustStoreDirWatch) drainAndAssert(_ *testing.T, _ int, _ string) {}
