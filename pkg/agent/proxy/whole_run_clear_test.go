package proxy

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMockManagerWholeRunClearOverflowFailsClosed(t *testing.T) {
	m := &MockManager{}
	m.wholeRunChanging.Store(true)

	vals := make([]string, 4096)
	for i := range vals {
		vals[i] = fmt.Sprintf("clear-value-token-%06d-xyz", i)
	}
	m.RecordWholeRunClearValues(vals)
	require.False(t, m.SeenWholeRunClearValue("brand-new-unseen-opaque-token-999"),
		"at exactly 4096 entries clear-value tracking has not overflowed yet")

	// The 4097th distinct clear value overflows the cap and must fail closed
	// for all future opaque-token lookups until resetWholeRunChangingState.
	m.RecordWholeRunClearValues([]string{"clear-value-token-overflow-4097"})
	require.True(t, m.SeenWholeRunClearValue("brand-new-unseen-opaque-token-999"),
		"after 4096 cap overflow SeenWholeRunClearValue must fail closed (return true)")

	m.resetWholeRunChangingState()
	require.False(t, m.SeenWholeRunClearValue("brand-new-unseen-opaque-token-999"),
		"resetWholeRunChangingState must clear the overflow flag")

	m.MarkWholeRunClearOverflow()
	require.True(t, m.SeenWholeRunClearValue("another-unseen-opaque-token-888"),
		"MarkWholeRunClearOverflow must fail closed")
}
