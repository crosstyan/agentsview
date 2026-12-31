package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/kept"
)

func TestTrendsDiskRejectsLateFillsAfterClose(t *testing.T) {
	for _, state := range []string{"unopened", "open"} {
		t.Run(state, func(t *testing.T) {
			t.Setenv("CACHE_DIRECTORY", t.TempDir())
			d := coretest.Open(t)
			if state == "open" {
				d.TrendsPartsDisk()
				require.True(t, d.TrendsDisk.Enabled())
			}
			require.NoError(t, d.Close())
			d.TrendsPartsDisk()
			assert.False(t, d.TrendsDisk.Put("late", "v1", []byte("result")))
		})
	}
}

func TestTrendsDiskRetainsLargePartsEstimate(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := coretest.Open(t)
	d.TrendsPartsDisk()
	// Model an all-time fill and a recent addition without allocating the payload.
	parts := []kept.Part[int64]{{ID: "history", Value: 128 << 20}, {ID: "recent", Value: 1 << 20}}
	kept.SaveParts(&d.TrendsDisk, "tools", "v1", parts, func(size int64) int64 { return size })
	got := kept.LoadParts[int64](&d.TrendsDisk, "tools", "v1")
	require.Equal(t, parts[1], got["recent"])
}
