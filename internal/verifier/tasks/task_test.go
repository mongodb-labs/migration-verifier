package tasks

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Workers claim priority tasks via a query that sorts on type, so the
// priority order must match lexicographical order.
func TestPriorityTypes_Sorted(t *testing.T) {
	assert.True(
		t,
		slices.IsSorted(PriorityTypes),
		"priority types (%v) must be in lexicographical order",
		PriorityTypes,
	)

	assert.NotContains(t, PriorityTypes, Primary, "workers never claim the primary task")
}
