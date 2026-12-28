//go:build windows

package utils

import (
	"fmt"
	"os"
)

const profileOpenExtraFlags = 0

func verifyExistingProfileFile(f *os.File) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("profile path %q is not a regular file (mode %s)", f.Name(), fi.Mode())
	}
	return nil
}
