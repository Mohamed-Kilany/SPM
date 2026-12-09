package webhook

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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
