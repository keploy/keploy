//go:build linux

package utils

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// processStartTimeOf returns /proc/<pid>/stat field 22 (starttime in clock
// ticks since boot), or 0 if pid <= 0 or /proc/<pid>/stat cannot be parsed.
func processStartTimeOf(pid int) uint64 {
	if pid <= 0 {
		return 0
	}
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0
	}
	return parseProcStatStartTime(data)
}

func parseProcStatStartTime(data []byte) uint64 {
	closeIdx := bytes.LastIndexByte(data, ')')
	if closeIdx < 0 {
		return 0
	}
	rest := strings.Fields(string(data[closeIdx+1:]))
	if len(rest) < 20 {
		return 0
	}
	st, err := strconv.ParseUint(rest[19], 10, 64)
	if err != nil {
		return 0
	}
	return st
}
