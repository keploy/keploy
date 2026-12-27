package integrations

import "testing"

func TestAllowOutsideChangedWriteReuse(t *testing.T) {
	for _, isWrite := range []bool{false, true} {
		for _, changed := range []bool{false, true} {
			for _, used := range []bool{false, true} {
				for _, answerHasData := range []bool{false, true} {
					got := AllowOutsideChangedWriteReuse(isWrite, changed, used, answerHasData)
					want := !isWrite || !changed || !used || !answerHasData
					if got != want {
						t.Fatalf("AllowOutsideChangedWriteReuse(isWrite=%v, changed=%v, used=%v, answerHasData=%v) = %v, want %v",
							isWrite, changed, used, answerHasData, got, want)
					}
				}
			}
		}
	}
}
