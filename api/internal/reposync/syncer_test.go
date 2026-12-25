package reposync

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestRepositorySyncIntervalFromEnv(t *testing.T) {
	t.Setenv("SPM_REPO_SYNC_SECONDS", "")
	assert.Equal(t, defaultSyncInterval, repositorySyncInterval())

	t.Setenv("SPM_REPO_SYNC_SECONDS", "120")
	assert.Equal(t, 2*time.Minute, repositorySyncInterval())

	t.Setenv("SPM_REPO_SYNC_SECONDS", "1")
	assert.Equal(t, defaultSyncInterval, repositorySyncInterval(), "below the minimum falls back to the default")

	t.Setenv("SPM_REPO_SYNC_SECONDS", "99999")
	assert.Equal(t, defaultSyncInterval, repositorySyncInterval(), "above the maximum falls back to the default")

	t.Setenv("SPM_REPO_SYNC_SECONDS", "not-a-number")
	assert.Equal(t, defaultSyncInterval, repositorySyncInterval())
}

func TestSetIntervalClampsBounds(t *testing.T) {
	syncer := &Syncer{}
	syncer.SetInterval(time.Second)
	assert.Equal(t, minSyncInterval, syncer.interval)
	syncer.SetInterval(72 * time.Hour)
	assert.Equal(t, maxSyncInterval, syncer.interval)
	syncer.SetInterval(2 * time.Minute)
	assert.Equal(t, 2*time.Minute, syncer.interval)
}

func TestBoundedMessageNormalizesWhitespaceAndLength(t *testing.T) {
	assert.Equal(t, "provider call failed", boundedMessage("provider\ncall failed"))
	assert.Equal(t, "provider call failed", boundedMessage(" provider \n call\tfailed "))
	message := boundedMessage(strings.Repeat("a", syncErrorLimit+50))
	assert.Len(t, message, syncErrorLimit)
}
