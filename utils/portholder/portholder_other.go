//go:build !linux && !darwin && !windows

package portholder

func heldOS(_ Proto, _ uint16, _ Options) (bool, error) {
	return false, nil
}
