package qs

import (
	"testing"

	qsv1 "github.com/omalloc/tavern/api/defined/v1/qs"
	storagev1 "github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/stretchr/testify/require"
)

type testBucket struct {
	storagev1.Bucket
	path string
	kind string
}

func (b testBucket) Path() string      { return b.path }
func (b testBucket) StoreType() string { return b.kind }
func (b testBucket) TopK(int) []string { return []string{b.path} }

func TestGraphDiskUsage(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	qs := &QsPlugin{}
	qs.collectBucketMetrics([]storagev1.Bucket{
		testBucket{path: "memory", kind: storagev1.TypeInMemory},
		testBucket{path: first, kind: storagev1.TypeNormal},
		testBucket{path: second, kind: storagev1.TypeHot},
	})
	g := qs.graph(10)
	require.Equal(t, []string{first, second}, g.HotUrls)
	require.Len(t, g.Disks, 1)
	require.Equal(t, first, g.Disks[0].Path)
	require.Positive(t, g.Disks[0].Total)
	require.Equal(t, float64(g.Disks[0].Total), g.Data["disk_total"])
	require.Equal(t, float64(g.Disks[0].Used), g.Data["disk_usage"])

	qs.disks = []qsv1.DiskUsage{{Used: 95, Total: 100}, {Used: 45, Total: 900}}
	g = qs.graph(10)
	require.Len(t, g.Disks, 2)
	require.Equal(t, 140.0, g.Data["disk_usage"])
	require.Equal(t, 1000.0, g.Data["disk_total"])
}

func TestGraphMetrics(t *testing.T) {
	qs := &QsPlugin{}
	require.NotContains(t, qs.graph(10).Data, "load1")
	qs.loadAvg = &load.AvgStat{Load1: 0, Load5: 0.75, Load15: 1.25}
	data := qs.graph(10).Data
	require.Contains(t, data, "load1")
	require.Zero(t, data["load1"])
	require.Equal(t, 0.75, data["load5"])
	require.Equal(t, 1.25, data["load15"])
}

func TestHotURLsByViewer(t *testing.T) {
	qs := &QsPlugin{hotUrls: [][]string{{"a", "b", "c"}, {"d", "e"}}}
	qs.collect.Store(true)
	qs.touchOrStart(24)
	qs.touchOrStart(10)
	require.Equal(t, 24, qs.hotLimit)
	require.Equal(t, []string{"a", "b", "d", "e"}, qs.graph(2).HotUrls)
	require.Equal(t, []string{"a", "b", "c", "d", "e"}, qs.graph(3).HotUrls)
}
