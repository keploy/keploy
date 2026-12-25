//go:build !unix

package mocknoise

import "testing"

func readOnlyString(t *testing.T, src string) string {
	t.Helper()
	return src
}
