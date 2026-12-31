package mocknoise

import "testing"

func TestIsWHOValuePrefix_UUIDAndPureHexRequireSeparator(t *testing.T) {
	wantFalse := []string{
		"2ef5acc8-0351-47b8-a812-b80ceb3a79c9",
		"9acc0aa7-4e2b-41a9-b8f0-123456789abc",
		"acc12345",
		"acc01234deadbeef",
		"2ef5acc8-suffix",
		"acc01234-suffix",
		"abaccdef035147b8a812b80ceb3a79c9",
	}
	for _, val := range wantFalse {
		if IsWHOValuePrefix(val) {
			t.Errorf("IsWHOValuePrefix(%q) = true, want false", val)
		}
	}

	wantTrue := []string{
		"acc-24567",
		"acc_12345",
		"acc:99",
		"acc-2ef5acc8-0351-47b8-a812-b80ceb3a79c9",
		"cust-2ef5acc8-0351-47b8-a812-b80ceb3a79c9",
		"tenant-2ef5acc8-0351-47b8-a812-b80ceb3a79c9",
	}
	for _, val := range wantTrue {
		if !IsWHOValuePrefix(val) {
			t.Errorf("IsWHOValuePrefix(%q) = false, want true", val)
		}
	}
}
