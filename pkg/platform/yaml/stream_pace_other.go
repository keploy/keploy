//go:build !linux

package yaml

import "os"

func paceStreamOutputFile(_ *os.File, _ int64, _ *int64) {}

func dropStreamOutputPages(_ *os.File, _ int64) {}
