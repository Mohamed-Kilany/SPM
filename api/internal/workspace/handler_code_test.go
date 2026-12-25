package workspace

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/gitengine"
)

func TestPaginateTreeEntriesHandlesTenThousandFiles(t *testing.T) {
	entries := make([]gitengine.RepositoryContentEntry, 10000)
	for i := range entries {
		name := fmt.Sprintf("file-%05d.txt", i)
		entries[i] = gitengine.RepositoryContentEntry{
			Type: "file", Name: name, Path: "generated/" + name, SHA: fmt.Sprintf("%040x", i),
			Size: int64(i),
		}
	}
	entries[9999].Name = "needle.go"
	entries[9999].Path = "generated/needle.go"

	started := time.Now()
	first, total, hasMore := paginateTreeEntries(entries, "", 0, 200)
	elapsed := time.Since(started)
	assert.Len(t, first, 200)
	assert.Equal(t, 10000, total)
	assert.True(t, hasMore)
	assert.Less(t, elapsed, 250*time.Millisecond, "tree pagination must stay bounded for 10,000 files")

	second, total, hasMore := paginateTreeEntries(entries, "", 200, 200)
	assert.Len(t, second, 200)
	assert.Equal(t, 10000, total)
	assert.True(t, hasMore)
	assert.NotEqual(t, first[0].Path, second[0].Path)

	filtered, total, hasMore := paginateTreeEntries(entries, "NEEDLE", 0, 200)
	require.Len(t, filtered, 1)
	assert.Equal(t, 1, total)
	assert.False(t, hasMore)
	assert.Equal(t, "needle.go", filtered[0].Name)

	beyond, total, hasMore := paginateTreeEntries(entries, "", 20000, 200)
	assert.NotNil(t, beyond)
	assert.Empty(t, beyond)
	assert.Equal(t, 10000, total)
	assert.False(t, hasMore)

	clamped, total, hasMore := paginateTreeEntries(entries, "", 0, 9999)
	assert.Len(t, clamped, defaultTreePageSize)
	assert.Equal(t, 10000, total)
	assert.True(t, hasMore)
}
