package workspace

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestNormalizeTags proves the API never sends SQL NULL for the NOT NULL
// test_cases.tags array, and that user input is trimmed and deduplicated.
func TestNormalizeTags(t *testing.T) {
	t.Run("nil becomes an empty non-nil slice", func(t *testing.T) {
		tags := normalizeTags(nil)
		assert.NotNil(t, tags)
		assert.Empty(t, tags)
	})

	t.Run("blank entries are dropped", func(t *testing.T) {
		tags := normalizeTags([]string{"", "  ", "smoke"})
		assert.Equal(t, []string{"smoke"}, tags)
	})

	t.Run("values are trimmed and deduplicated in order", func(t *testing.T) {
		tags := normalizeTags([]string{" regression ", "smoke", "regression", "Smoke"})
		assert.Equal(t, []string{"regression", "smoke", "Smoke"}, tags)
	})
}
