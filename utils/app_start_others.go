//go:build !linux && !darwin

package utils

func processStartTimeOf(_ int) uint64 {
	return 0
}
