package webhook

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"spm-platform/api/internal/cdengine"
)

func TestBuildDurationMS(t *testing.T) {
	start := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	end := start.Add(90 * time.Second)
	before := start.Add(-time.Second)

	assert.Equal(t, int64(90000), buildDurationMS(&start, &end))
	assert.Equal(t, int64(0), buildDurationMS(nil, &end))
	assert.Equal(t, int64(0), buildDurationMS(&start, nil))
	assert.Equal(t, int64(0), buildDurationMS(&start, &before))
}

func TestParseArgoTime(t *testing.T) {
	parsed := parseArgoTime("2026-12-09T10:15:30+02:00")
	if parsed == nil {
		t.Fatal("parseArgoTime() = nil for a valid timestamp")
	}
	assert.Equal(t, time.Date(2026, 12, 9, 8, 15, 30, 0, time.UTC), parsed.UTC())
	assert.Nil(t, parseArgoTime(""))
	assert.Nil(t, parseArgoTime("not-a-time"))
}

func TestArgoApplicationCounts(t *testing.T) {
	app := func(sync, health string) cdengine.ArgoApplication {
		var value cdengine.ArgoApplication
		value.Status.Sync.Status = sync
		value.Status.Health.Status = health
		return value
	}
	total, drifted, degraded := argoApplicationCounts([]cdengine.ArgoApplication{
		app("Synced", "Healthy"),
		app("OutOfSync", "Healthy"),
		app("Synced", "Degraded"),
		app("OutOfSync", "Missing"),
	})
	assert.Equal(t, 4, total)
	assert.Equal(t, 2, drifted)
	assert.Equal(t, 2, degraded)
}

func TestCommitSHAFromRevision(t *testing.T) {
	sha := "0123456789abcdef0123456789abcdef01234567"
	assert.Equal(t, sha, commitSHAFromRevision(sha))
	assert.Equal(t, sha, commitSHAFromRevision("  "+sha+"  "))
	assert.Empty(t, commitSHAFromRevision("main"))
	assert.Empty(t, commitSHAFromRevision("0123456789abcdef0123456789abcdef0123456z"))
}

func TestDeliverySyncerConfiguration(t *testing.T) {
	t.Setenv("SPM_DELIVERY_RECONCILE_SECONDS", "45")
	t.Setenv("SPM_BUILD_STALE_MINUTES", "120")

	syncer := NewDeliverySyncer(nil, nil, nil, nil)
	assert.Equal(t, 45*time.Second, syncer.interval)
	assert.Equal(t, 120*time.Minute, syncer.staleAfter)

	syncer.SetStaleAfter(5 * time.Minute)
	assert.Equal(t, 5*time.Minute, syncer.staleAfter)
	syncer.SetStaleAfter(0)
	assert.Equal(t, 5*time.Minute, syncer.staleAfter, "a non-positive override is ignored")
}

func TestDeliverySyncerConfigurationFallsBackForInvalidValues(t *testing.T) {
	t.Setenv("SPM_DELIVERY_RECONCILE_SECONDS", "1")
	t.Setenv("SPM_BUILD_STALE_MINUTES", "999999")

	syncer := NewDeliverySyncer(nil, nil, nil, nil)
	assert.Equal(t, 30*time.Second, syncer.interval)
	assert.Equal(t, 60*time.Minute, syncer.staleAfter)
}

func TestDeliverySyncerDefaults(t *testing.T) {
	t.Setenv("SPM_DELIVERY_RECONCILE_SECONDS", "")
	t.Setenv("SPM_BUILD_STALE_MINUTES", "")

	syncer := NewDeliverySyncer(nil, nil, nil, nil)
	assert.Equal(t, 30*time.Second, syncer.interval)
	assert.Equal(t, 60*time.Minute, syncer.staleAfter)
}
